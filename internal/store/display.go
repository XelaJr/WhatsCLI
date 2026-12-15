package store

import (
	"context"
	"database/sql"
	"errors"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func (s *Store) Display(ctx context.Context) (model.Display, error) {
	var d model.Display
	err := s.db.QueryRowContext(ctx, "SELECT show_media,keep_visible FROM wc_display WHERE id=1").Scan(&d.ShowMedia, &d.KeepVisible)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Display{}, nil
	}
	return d, err
}

func (s *Store) SaveDisplay(ctx context.Context, d model.Display) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO wc_display(id,show_media,keep_visible) VALUES(1,?,?)
		ON CONFLICT(id) DO UPDATE SET show_media=excluded.show_media,keep_visible=excluded.keep_visible
	`, d.ShowMedia, d.KeepVisible)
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
	_, err = w.tx.ExecContext(w.ctx, `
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
	return err
}

// Media requires the exact displayed message, including the canonical chat
// and author. A new snapshot is needed if an alias has changed.
func (s *Store) Media(ctx context.Context, m model.Message) (model.Media, error) {
	var data model.Media
	err := s.db.QueryRowContext(ctx, `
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

// RestoreMedia can only fill an absent attachment on a still-visible
// original. A delayed phone reply must never insert a message, undo a
// deletion, overwrite newer metadata or change the chat's unread count.
func (s *Store) RestoreMedia(ctx context.Context, items []model.Message) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		for _, m := range items {
			if !m.MissingImage() || m.Media == nil || (len(m.Media.Thumbnail) == 0 && len(m.Media.Download) == 0) {
				continue
			}
			_, err := tx.ExecContext(ctx, `
				INSERT INTO wc_media(seq,thumbnail,download)
				SELECT m.seq,?,? FROM wc_messages m JOIN wc_chats c ON c.jid=m.jid
				WHERE m.jid=? AND m.mid=? AND m.kind=? AND m.ts=? AND m.mine=? AND m.sender_id=?
					AND m.edited_at=0 AND m.expires=? AND (m.expires=0 OR m.expires>unixepoch())
					AND c.locked=0 AND c.visible=1
				ON CONFLICT(seq) DO NOTHING
			`, m.Media.Thumbnail, m.Media.Download, m.ChatID, m.ID, m.Kind, m.Timestamp, m.FromMe, m.SenderID, m.ExpiresAt)
			if err != nil {
				return err
			}
		}
		return nil
	})
}
