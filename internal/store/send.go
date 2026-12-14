package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/binary"
	"errors"
	"strings"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// A retry must match the original destination, body and quoted ID. Prefix the
// body with its byte length so the boundary cannot be confused with the quote.
func digest(m model.Message) []byte {
	hash := sha256.New()
	var size [8]byte
	binary.BigEndian.PutUint64(size[:], uint64(len(m.Text)))
	hash.Write(size[:])
	hash.Write([]byte(m.Text))
	hash.Write([]byte(m.ReplyTo))
	return hash.Sum(nil)
}

// Reserve durably commits a pending message and its optional idempotency key
// before allowing a network operation. Only created=true authorizes dispatch.
func (s *Store) Reserve(ctx context.Context, key string, m model.Message) (model.Message, bool, error) {
	if len(key) > MaxKeyBytes || !m.FromMe || m.Edited || (m.Kind != "" && m.Kind != "text") ||
		!utf8.ValidString(m.Text) || strings.TrimSpace(m.Text) == "" || len(m.Text) > model.MaxTextBytes {
		return model.Message{}, false, model.ErrInvalid
	}
	var reserved model.Message
	var created bool
	err := s.write(ctx, func(tx *sql.Tx) error {
		w := newWriter(ctx, tx)
		jid, err := w.resolve(m.ChatID)
		if err != nil {
			return err
		}
		state, err := w.state(jid)
		if err != nil {
			return err
		}
		if state.locked {
			return model.ErrLocked
		}
		if jid != m.ChatID {
			// Don't redirect a pending request if the alias changed after
			// the service validated the recipient.
			return model.ErrNotFound
		}
		if key != "" {
			hash := sha256.Sum256([]byte(key))
			body := digest(m)
			var originalChat, mid string
			var originalDigest []byte
			err := tx.QueryRowContext(ctx, `
				SELECT jid,mid,digest FROM wc_sends WHERE key_hash=?
			`, hash[:]).Scan(&originalChat, &mid, &originalDigest)
			switch {
			case err == nil:
				if originalChat != jid || !bytes.Equal(body, originalDigest) {
					return model.ErrConflict
				}
				reserved, err = lookupMessage(ctx, tx, jid, mid)
				if err != nil && !errors.Is(err, model.ErrNotFound) {
					return err
				}
				if err != nil || reserved.Kind == "deleted" || !reserved.FromMe {
					return model.ErrConflict
				}
				return nil
			case !errors.Is(err, sql.ErrNoRows):
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wc_sends(key_hash,jid,mid,digest) VALUES(?,?,?,?)
			`, hash[:], jid, m.ID, body); err != nil {
				return err
			}
		}
		// A revoke can arrive while a send is waiting for the writer lock.
		// Check the target against the same snapshot used for dispatch.
		if m.ReplyTo != "" {
			var exists bool
			if err := tx.QueryRowContext(ctx, `
				SELECT EXISTS(SELECT 1 FROM wc_messages WHERE jid=? AND mid=? AND kind<>'deleted'
				AND (expires=0 OR expires>unixepoch()))
			`, jid, m.ReplyTo).Scan(&exists); err != nil {
				return err
			}
			if !exists {
				return model.ErrNotFound
			}
		}
		m.Status = "pending"
		if state.timer > 0 && m.Timestamp >= state.timerVersion {
			m.ExpiresAt = m.Timestamp + state.timer
		}
		reserved, created, err = w.add(m, false)
		if err != nil {
			return err
		}
		if !created {
			return model.ErrConflict
		}
		return w.finish()
	})
	if err != nil {
		return model.Message{}, false, err
	}
	return reserved, created, nil
}
