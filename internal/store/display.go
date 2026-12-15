package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func (s *Store) Display(ctx context.Context) (model.Display, error) {
	if err := ctx.Err(); err != nil {
		return model.Display{}, err
	}
	dispGen, ext, usable := s.epoch.readDisplayToken()
	if usable {
		if d, ok := s.cache.getDisplay(dispGen, ext); ok {
			return d, nil
		}
	}
	var d model.Display
	err := s.reader().QueryRowContext(bgCtx, "SELECT show_media,keep_visible FROM wc_display WHERE id=1").Scan(&d.ShowMedia, &d.KeepVisible)
	if errors.Is(err, sql.ErrNoRows) {
		d, err = model.Display{}, nil
	}
	if err != nil {
		return model.Display{}, err
	}
	if usable {
		s.cache.setDisplay(dispGen, ext, d)
	}
	return d, nil
}

func (s *Store) SaveDisplay(ctx context.Context, d model.Display) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}
	s.epoch.inStoreWrite.Add(1)
	s.epoch.displayGen.Add(1)
	_, err := s.db.ExecContext(bgCtx, `
		INSERT INTO wc_display(id,show_media,keep_visible) VALUES(1,?,?)
		ON CONFLICT(id) DO UPDATE SET show_media=excluded.show_media,keep_visible=excluded.keep_visible
	`, d.ShowMedia, d.KeepVisible)
	if err == nil {
		s.cache.setDisplayOnWrite(d)
	}
	s.epoch.displayGen.Add(1)
	s.epoch.inStoreWrite.Add(-1)
	return err
}

// Attach only to an accepted original, never to the sender of a conflicting
// replay or to a tombstone. A subsequent sync can fill in a missing preview
// for a message that was indexed before previews were supported.
func (w *writer) attachMedia(m model.Message) error {
	if (m.Kind != "image" && m.Kind != "sticker") ||
		(len(m.Media.Thumbnail) == 0 && len(m.Media.Download) == 0) {
		return nil
	}
	jid, err := w.resolve(m.ChatID)
	if err != nil {
		return err
	}
	if m.SenderID != "" && !m.FromMe {
		m.SenderID, err = w.resolve(m.SenderID)
		if err != nil {
			return err
		}
	}
	res, err := w.tx.ExecContext(bgCtx, `
		INSERT INTO wc_media(seq,thumbnail,download)
		SELECT seq,?,? FROM wc_messages
		WHERE jid=? AND mid=? AND kind=? AND ts=? AND mine=? AND (mine=1 OR sender_id=?)
			AND (expires=0 OR expires>unixepoch())
		ON CONFLICT(seq) DO UPDATE SET
			thumbnail=coalesce(wc_media.thumbnail,excluded.thumbnail),
			download=coalesce(wc_media.download,excluded.download)
		WHERE (wc_media.thumbnail IS NULL AND excluded.thumbnail IS NOT NULL)
			OR (wc_media.download IS NULL AND excluded.download IS NOT NULL)
	`, m.Media.Thumbnail, m.Media.Download, jid, m.ID, m.Kind, m.Timestamp, m.FromMe, m.SenderID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		if _, err := w.tx.ExecContext(bgCtx, `
			UPDATE wc_messages SET has_media=1 WHERE jid=? AND mid=? AND has_media=0
		`, jid, m.ID); err != nil {
			return err
		}
		w.scope.addMsgJID(jid)
		w.scope.globalSearch = true
	}
	return nil
}

// Media requires the exact displayed message, including the canonical chat
// and author. A new snapshot is needed if an alias has changed.
func (s *Store) Media(ctx context.Context, m model.Message) (model.Media, error) {
	if err := ctx.Err(); err != nil {
		return model.Media{}, err
	}
	var data model.Media
	err := s.reader().QueryRowContext(bgCtx, `
		SELECT a.thumbnail,a.download FROM wc_messages m
		JOIN wc_media a ON a.seq=m.seq JOIN wc_chats c ON c.jid=m.jid
		WHERE m.jid=? AND m.mid=? AND m.kind=? AND m.ts=? AND m.mine=? AND m.sender_id=?
			AND m.kind IN ('image','sticker') AND (m.expires=0 OR m.expires>unixepoch())
			AND c.locked=0 AND c.visible=1
	`, m.ChatID, m.ID, m.Kind, m.Timestamp, m.FromMe, m.SenderID).Scan(&data.Thumbnail, &data.Download)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Media{}, model.ErrNotFound
	}
	return data, err
}

// MediaDownload reads only the attachment download reference with the same
// identity and privacy checks as Media, avoiding allocating thumbnail bytes.
func (s *Store) MediaDownload(ctx context.Context, m model.Message) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var download []byte
	err := s.reader().QueryRowContext(bgCtx, `
		SELECT a.download FROM wc_messages m
		JOIN wc_media a ON a.seq=m.seq JOIN wc_chats c ON c.jid=m.jid
		WHERE m.jid=? AND m.mid=? AND m.kind=? AND m.ts=? AND m.mine=? AND m.sender_id=?
			AND m.kind IN ('image','sticker') AND (m.expires=0 OR m.expires>unixepoch())
			AND c.locked=0 AND c.visible=1
	`, m.ChatID, m.ID, m.Kind, m.Timestamp, m.FromMe, m.SenderID).Scan(&download)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, model.ErrNotFound
	}
	return download, err
}

// RestoreMedia can only fill an absent attachment on a still-visible
// original. A delayed phone reply must never insert a message, undo a
// deletion, overwrite newer metadata or change the chat's unread count.
func (s *Store) RestoreMedia(ctx context.Context, items []model.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	hasWork := false
	for _, m := range items {
		if m.MissingImage() && m.Media != nil && (len(m.Media.Thumbnail) > 0 || len(m.Media.Download) > 0) {
			hasWork = true
			break
		}
	}
	if !hasWork {
		return nil
	}
	return s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		var scope writeScope
		for _, m := range items {
			if !m.MissingImage() || m.Media == nil || (len(m.Media.Thumbnail) == 0 && len(m.Media.Download) == 0) {
				continue
			}
			res, err := tx.ExecContext(bgCtx, `
				INSERT INTO wc_media(seq,thumbnail,download)
				SELECT m.seq,?,? FROM wc_messages m JOIN wc_chats c ON c.jid=m.jid
				WHERE m.jid=? AND m.mid=? AND m.kind=? AND m.ts=? AND m.mine=? AND m.sender_id=?
					AND m.edited_at=0 AND m.expires=? AND (m.expires=0 OR m.expires>unixepoch())
					AND c.locked=0 AND c.visible=1
				ON CONFLICT(seq) DO NOTHING
			`, m.Media.Thumbnail, m.Media.Download, m.ChatID, m.ID, m.Kind, m.Timestamp, m.FromMe, m.SenderID, m.ExpiresAt)
			if err != nil {
				return writeScope{}, nil, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				if _, err := tx.ExecContext(bgCtx, `
					UPDATE wc_messages SET has_media=1 WHERE jid=? AND mid=? AND has_media=0
				`, m.ChatID, m.ID); err != nil {
					return writeScope{}, nil, err
				}
				scope.addMsgJID(m.ChatID)
			}
		}
		return scope, nil, nil
	})
}
