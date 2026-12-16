package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// A retry must match the original destination, body and quoted ID. Prefix the
// body with its byte length so the boundary cannot be confused with the quote.
func digest(m model.Message) [sha256.Size]byte {
	hash := sha256.New()
	if m.Kind == "image" {
		// Keep historical text digests unchanged. No valid text length can
		// start with this prefix. The following JPEG hash is fixed-width.
		hash.Write([]byte("image\x00"))
		hash.Write(m.Media.UploadSHA256[:])
	}
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(m.Text)))
	hash.Write(size[:])
	_, _ = io.WriteString(hash, m.Text)
	_, _ = io.WriteString(hash, m.ReplyTo)
	var out [sha256.Size]byte
	hash.Sum(out[:0])
	return out
}

// Reserve durably commits a pending message and its optional idempotency key
// before allowing a network operation. Only created=true authorizes dispatch.
func (s *Store) Reserve(ctx context.Context, key string, m model.Message) (model.Message, bool, error) {
	maxBody := model.MaxTextBytes
	switch m.Kind {
	case "image":
		if m.Media == nil || m.Media.UploadSHA256 == nil || len(m.Media.Download) != 0 ||
			len(m.Media.Thumbnail) == 0 || len(m.Media.Thumbnail) > model.MaxThumbnailBytes {
			return model.Message{}, false, model.ErrInvalid
		}
		maxBody += len("[Imagen] ")
	case "", "text":
	default:
		return model.Message{}, false, model.ErrInvalid
	}
	if len(key) > MaxKeyBytes || !m.FromMe || m.Edited ||
		!utf8.ValidString(m.Text) || strings.TrimSpace(m.Text) == "" || len(m.Text) > maxBody {
		return model.Message{}, false, model.ErrInvalid
	}
	var reserved model.Message
	var created bool
	err := s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		w, err := newWriter(ctx, s, tx)
		if err != nil {
			return writeScope{}, nil, err
		}
		defer w.releaseBuffers()
		jid, err := w.resolve(m.ChatID)
		if err != nil {
			return writeScope{}, nil, err
		}
		state, err := w.state(jid)
		if err != nil {
			return writeScope{}, nil, err
		}
		if state.locked {
			return writeScope{}, nil, model.ErrLocked
		}
		if jid != m.ChatID {
			// Don't redirect a pending request if the alias changed after
			// the service validated the recipient.
			return writeScope{}, nil, model.ErrNotFound
		}
		if key != "" {
			var keyBuf [MaxKeyBytes]byte
			kn := copy(keyBuf[:], key)
			hash := sha256.Sum256(keyBuf[:kn])
			body := digest(m)
			var originalChat, mid string
			var originalDigest []byte
			err := tx.QueryRowContext(bgCtx, `
				SELECT jid,mid,digest FROM wc_sends WHERE key_hash=?
			`, hash[:]).Scan(&originalChat, &mid, &originalDigest)
			switch {
			case err == nil:
				if originalChat != jid || !bytes.Equal(body[:], originalDigest) {
					return writeScope{}, nil, model.ErrConflict
				}
				reserved, err = lookupMessage(ctx, tx, jid, mid)
				if err != nil && !errors.Is(err, model.ErrNotFound) {
					return writeScope{}, nil, err
				}
				if err != nil || reserved.Kind == "deleted" || !reserved.FromMe {
					return writeScope{}, nil, model.ErrConflict
				}
				return writeScope{}, nil, nil
			case !errors.Is(err, sql.ErrNoRows):
				return writeScope{}, nil, err
			}
			if _, err := tx.ExecContext(bgCtx, `
				INSERT INTO wc_sends(key_hash,jid,mid,digest) VALUES(?,?,?,?)
			`, hash[:], jid, m.ID, body[:]); err != nil {
				return writeScope{}, nil, err
			}
		}
		// A revoke can arrive while a send is waiting for the writer lock.
		// Check the target against the same snapshot used for dispatch.
		if m.ReplyTo != "" {
			var exists bool
			if err := tx.QueryRowContext(bgCtx, `
				SELECT EXISTS(SELECT 1 FROM wc_messages WHERE jid=? AND mid=? AND kind<>'deleted'
				AND (expires=0 OR expires>unixepoch()))
			`, jid, m.ReplyTo).Scan(&exists); err != nil {
				return writeScope{}, nil, err
			}
			if !exists {
				return writeScope{}, nil, model.ErrNotFound
			}
		}
		m.Status = "pending"
		if state.timer > 0 && m.Timestamp >= state.timerVersion {
			m.ExpiresAt = m.Timestamp + state.timer
		}
		reserved, created, err = w.add(m, false, -1)
		if err != nil {
			return writeScope{}, nil, err
		}
		if !created {
			return writeScope{}, nil, model.ErrConflict
		}
		if err := w.finish(); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.refreshDirtyPreviews(); err != nil {
			return writeScope{}, nil, err
		}
		ext := s.epoch.extGen.Load()
		return w.scope, func() {
			if w.overridesEmpty {
				s.setHasOverrides(false, ext)
			}
		}, nil
	})
	if err != nil {
		return model.Message{}, false, err
	}
	return reserved, created, nil
}

// SaveUpload binds the authenticated reference to the pending thumbnail before
// sending the key. An upload can take seconds, so check the reservation, timer
// and quoted message again in the same transaction. Never recreate a row.
func (s *Store) SaveUpload(ctx context.Context, m model.Message, quote *model.Message, ref []byte) error {
	if len(ref) == 0 || len(ref) > model.MaxImageBytes || (quote == nil) != (m.ReplyTo == "") {
		return model.ErrInvalid
	}
	return s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		if quote != nil {
			current, err := lookupMessage(ctx, tx, m.ChatID, m.ReplyTo)
			if err != nil {
				return writeScope{}, nil, err
			}
			if !quote.SameAttachment(current) || quote.Text != current.Text || current.Kind == "deleted" {
				return writeScope{}, nil, model.ErrNotFound
			}
		}
		res, err := tx.ExecContext(bgCtx, `
			UPDATE wc_media SET download=? WHERE download IS NULL AND seq=(
				SELECT m.seq FROM wc_messages m JOIN wc_chats c ON c.jid=m.jid
				WHERE m.jid=? AND m.mid=? AND m.mine=1 AND m.kind='image' AND m.status=1
					AND m.ts=? AND m.expires=? AND m.reply_to=? AND m.body=? AND m.edited_at=0
					AND (m.expires=0 OR m.expires>unixepoch())
					AND (coalesce(c.timer,0)=0 OR (m.expires>0 AND m.expires-m.ts<=c.timer))
					AND c.locked=0 AND c.visible=1
			)
		`, ref, m.ChatID, m.ID, m.Timestamp, m.ExpiresAt, m.ReplyTo, m.Text)
		if err != nil {
			return writeScope{}, nil, err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return writeScope{}, nil, model.ErrNotFound
		}
		return writeScope{}, nil, nil
	})
}
