package store

import (
	"maps"
	"slices"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// WhatsApp can initially identify a contact by LID and disclose the phone JID
// later. Flatten links and migrate both chat rows and group participants in the
// same transaction, before interpreting any other part of the batch.
func (w *writer) mergeAliases(aliases map[string]string) error {
	if len(aliases) == 0 {
		return nil
	}
	for _, old := range slices.Sorted(maps.Keys(aliases)) {
		source, err := w.resolve(old)
		if err != nil {
			return err
		}
		target, err := w.resolve(aliases[old])
		if err != nil {
			return err
		}
		if source == target {
			continue
		}
		if source != old {
			// A conflicting rebind could mix unrelated recipients.
			return model.ErrInvalid
		}
		if !w.aliasesDirty {
			w.aliases = maps.Clone(w.aliases)
			if w.aliases == nil {
				w.aliases = make(map[string]string, len(aliases))
			}
			w.aliasesDirty = true
		}
		w.scope.meta = true
		if _, err := w.tx.ExecContext(bgCtx, "INSERT INTO wc_aliases(source,target) VALUES(?,?)", old, target); err != nil {
			return err
		}
		if _, err := w.tx.ExecContext(bgCtx, "UPDATE wc_aliases SET target=? WHERE target=?", target, old); err != nil {
			return err
		}
		for k, v := range w.aliases {
			if v == old {
				w.aliases[k] = target
			}
		}
		w.aliases[old] = target
		if _, err := w.tx.ExecContext(bgCtx, "UPDATE wc_messages SET sender_id=? WHERE sender_id=? AND sender_id<>''", target, old); err != nil {
			return err
		}
		if err := w.moveOverrides(old, target); err != nil {
			return err
		}
		if err := w.mergeChat(old, target); err != nil {
			return err
		}
		if err := w.moveExpiries(old, target); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) moveOverrides(old, target string) error {
	result, err := w.tx.ExecContext(bgCtx, `
		INSERT INTO wc_overrides(jid,mid,author,ts,kind,body,expires,gc)
		SELECT CASE WHEN jid=?1 THEN ?2 ELSE jid END,mid,
			CASE WHEN author='peer:'||?1 THEN 'peer:'||?2 ELSE author END,ts,kind,body,expires,gc
		FROM wc_overrides WHERE jid=?1 OR author='peer:'||?1
		ON CONFLICT(jid,mid,author) DO UPDATE SET
			ts=excluded.ts,kind=excluded.kind,body=excluded.body,expires=excluded.expires,gc=excluded.gc
		WHERE kind<>'deleted' AND (excluded.kind='deleted' OR ts<excluded.ts)
	`, old, target)
	if err != nil {
		return err
	}
	if changed, _ := result.RowsAffected(); changed > 0 {
		w.firstSeq = 1
		w.addedOverride = true
		w.scope.expiry = true
	}
	_, err = w.tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE jid=?1 OR author='peer:'||?1", old)
	return err
}

func (w *writer) mergeChat(old, target string) error {
	result, err := w.tx.ExecContext(bgCtx, `
		INSERT INTO wc_chats(jid,name,name_rank,search_name,is_group,visible,locked,last_ts,read_ts,read_seq,history_ts,clear_ts,unread,timer,timer_version,preview_dirty)
		SELECT ?,name,name_rank,search_name,is_group,visible,locked,last_ts,read_ts,read_seq,history_ts,clear_ts,unread,timer,timer_version,1
		FROM wc_chats WHERE jid=?
		ON CONFLICT(jid) DO UPDATE SET
			name=CASE WHEN name='' OR excluded.name_rank>name_rank THEN excluded.name ELSE name END,
			search_name=CASE WHEN name='' OR excluded.name_rank>name_rank THEN excluded.search_name ELSE search_name END,
			name_rank=max(name_rank,excluded.name_rank),
			is_group=max(is_group,excluded.is_group),
			visible=max(visible,excluded.visible),
			locked=locked|excluded.locked,
			last_ts=max(last_ts,excluded.last_ts),
			read_ts=max(read_ts,excluded.read_ts),
			read_seq=max(read_seq,excluded.read_seq),
			history_ts=max(history_ts,excluded.history_ts),
			clear_ts=max(clear_ts,excluded.clear_ts),
			unread=max(unread,excluded.unread),
			timer=CASE WHEN timer IS NULL OR (excluded.timer IS NOT NULL AND excluded.timer_version>timer_version)
				THEN excluded.timer ELSE timer END,
			timer_version=max(timer_version,excluded.timer_version),
			preview_dirty=1
	`, target, old)
	if err != nil {
		return err
	}
	if moved, err := result.RowsAffected(); err != nil || moved == 0 {
		return err
	}
	// Reconcile overlapping history without undoing an edit or a revocation.
	const overlap = `
		FROM wc_messages AS src
		WHERE dst.jid=?1 AND src.jid=?2 AND src.mid=dst.mid
			AND src.mine=dst.mine AND (src.mine=1 OR src.sender_id=dst.sender_id)`
	queries := [...]string{
		`UPDATE wc_messages AS dst SET body=src.body,kind=src.kind,edited_at=src.edited_at,reply_to=src.reply_to` +
			overlap + ` AND dst.kind<>'deleted' AND (src.kind='deleted' OR src.edited_at>dst.edited_at)`,
		`UPDATE wc_messages AS dst SET status=max(dst.status,src.status),
			expires=CASE WHEN src.expires>0 AND (dst.expires=0 OR src.expires<dst.expires)
				THEN src.expires ELSE dst.expires END` + overlap,
		// If both histories contain this message, the destination sequence
		// survives. Preserve a matching preview before the duplicate cascades.
		`INSERT INTO wc_media(seq,thumbnail,download)
			SELECT dst.seq,a.thumbnail,a.download FROM wc_messages src
			JOIN wc_media a ON a.seq=src.seq
			JOIN wc_messages dst ON dst.jid=?1 AND dst.mid=src.mid
			WHERE src.jid=?2 AND src.ts=dst.ts AND src.kind=dst.kind
				AND src.mine=dst.mine AND (src.mine=1 OR src.sender_id=dst.sender_id)
			ON CONFLICT(seq) DO UPDATE SET
				thumbnail=coalesce(wc_media.thumbnail,excluded.thumbnail),
				download=coalesce(wc_media.download,excluded.download)`,
		`UPDATE wc_messages SET has_media=1
			WHERE jid=?1 AND kind IN ('image','sticker') AND has_media=0
				AND EXISTS (SELECT 1 FROM wc_media a WHERE a.seq=wc_messages.seq)`,
		"UPDATE OR IGNORE wc_messages SET jid=?1 WHERE jid=?2",
		"UPDATE wc_sends SET jid=?1 WHERE jid=?2",
	}
	for _, query := range queries {
		if _, err := w.tx.ExecContext(bgCtx, query, target, old); err != nil {
			return err
		}
	}
	if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_messages WHERE jid=?", old); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_chats WHERE jid=?", old); err != nil {
		return err
	}
	w.firstSeq = 1
	w.scope.expiry = true
	w.markPreviewDirty(target)
	var mask int
	var before int64
	if err := w.tx.QueryRowContext(bgCtx, "SELECT locked,clear_ts FROM wc_chats WHERE jid=?", target).Scan(&mask, &before); err != nil {
		return err
	}
	if mask != 0 {
		return w.lock(target, mask)
	}
	if before >= 0 {
		return w.clearBefore(target, before)
	}
	return nil
}

func (w *writer) moveExpiries(old, target string) error {
	if _, err := w.tx.ExecContext(bgCtx, `
		UPDATE OR IGNORE wc_expired SET jid=CASE WHEN jid=?1 THEN ?2 ELSE jid END,
			author=CASE WHEN author='peer:'||?1 THEN 'peer:'||?2 ELSE author END
		WHERE jid=?1 OR author='peer:'||?1
	`, old, target); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_expired WHERE jid=?1 OR author='peer:'||?1", old); err != nil {
		return err
	}
	res, err := w.tx.ExecContext(bgCtx, `
		DELETE FROM wc_messages WHERE seq IN (
			SELECT m.seq FROM wc_expired e JOIN wc_messages m USING(jid,mid,author)
			WHERE e.jid=?1 OR e.author='peer:'||?1
		)
	`, target)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		w.scope.expiry = true
		w.markPreviewDirty(target)
	}
	return nil
}
