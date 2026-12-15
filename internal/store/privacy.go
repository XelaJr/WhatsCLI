package store

import (
	"github.com/XelaJr/WhatsCLI/internal/model"
)

// Chat locks and advanced sharing restrictions are independent bits. Clearing
// one must not reveal a chat still protected by the other.
func (w *writer) setLocks(changes map[string]bool, bit int) error {
	if len(changes) == 0 {
		return nil
	}
	w.scope.meta = true
	flags := make(map[string]bool, len(changes))
	for id, enabled := range changes {
		jid, err := w.resolve(id)
		if err != nil {
			return err
		}
		flags[jid] = flags[jid] || enabled
	}
	for jid, enabled := range flags {
		if !enabled {
			if _, err := w.tx.ExecContext(bgCtx, "UPDATE wc_chats SET locked=locked&~? WHERE jid=?", bit, jid); err != nil {
				return err
			}
			continue
		}
		if err := w.ensure(jid); err != nil {
			return err
		}
		if err := w.lock(jid, bit); err != nil {
			return err
		}
	}
	return nil
}

func (w *writer) lock(jid string, mask int) error {
	w.scope.meta = true
	w.scope.expiry = true
	if _, err := w.tx.ExecContext(bgCtx, `
		UPDATE wc_chats SET locked=locked|?,visible=0,unread=0,name='',name_rank=0,search_name='',last_ts=0,
			preview='',preview_ts=0,preview_exp=0,preview_dirty=0
		WHERE jid=?
	`, mask, jid); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_messages WHERE jid=?", jid); err != nil {
		return err
	}
	_, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE jid=?", jid)
	return err
}

func (w *writer) clearBefore(jid string, before int64) error {
	if err := w.ensure(jid); err != nil {
		return err
	}
	w.scope.chatsList = true
	w.scope.addChatJID(jid)
	w.scope.addMsgJID(jid)
	w.scope.globalSearch = true
	w.scope.expiry = true
	w.markPreviewDirty(jid)
	if _, err := w.tx.ExecContext(bgCtx, `
		UPDATE wc_chats SET clear_ts=max(clear_ts,?1),unread=CASE WHEN last_ts<=?1 THEN 0 ELSE unread END,
			preview_dirty=CASE WHEN preview_ts<=?1 THEN 1 ELSE preview_dirty END
		WHERE jid=?2
	`, before, jid); err != nil {
		return err
	}
	if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_messages WHERE jid=? AND ts<=?", jid, before); err != nil {
		return err
	}
	_, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE jid=? AND ts<=?", jid, before)
	return err
}

// Only the authenticated outer envelope can identify a sender. The adapter
// leaves SenderID empty for administrator removals and local tombstones.
// The local account can legitimately have more than one device/sender JID.
type mutation struct {
	jid, mid, author string
	ts               int64
	kind, body       string
	expires          int64
}

func (w *writer) mutate(m model.Message) error {
	if !validID(m.ID) || m.Timestamp < 0 || m.ExpiresAt < 0 {
		return model.ErrInvalid
	}
	jid, err := w.resolve(m.ChatID)
	if err != nil {
		return err
	}
	state, err := w.state(jid)
	if err != nil {
		return err
	}
	if state.locked || m.Timestamp <= state.cleared {
		return nil
	}
	change := mutation{jid: jid, mid: m.ID, ts: max(m.Timestamp, 1), kind: m.Kind, body: m.Text, expires: m.ExpiresAt}
	switch {
	case m.Kind == "deleted" && m.SenderID == "":
		change.author = ""
	case m.FromMe:
		change.author = "self"
	case m.SenderID != "":
		id, err := w.resolve(m.SenderID)
		if err != nil {
			return err
		}
		m.SenderID = id
		change.author = "peer:" + id
	default:
		return nil
	}
	if m.Kind == "deleted" {
		change.body, change.expires = "", 0
	} else if m.ExpiresAt > 0 && m.ExpiresAt <= w.now {
		m.ChatID = jid
		return w.expire(m)
	}
	updated, err := w.applyChange(change)
	if err != nil {
		return err
	}
	if updated {
		w.scope.chatsList = true
		w.scope.addChatJID(jid)
		w.scope.addMsgJID(jid)
		w.scope.globalSearch = true
		if change.expires > 0 {
			w.scope.expiry = true
		}
		w.markPreviewDirty(jid)
		return nil
	}
	// History can arrive after a deletion. Hold unmatched changes privately
	// until the original arrives. Never stage a spoof against an existing row.
	gc := change.expires
	if change.kind != "deleted" && gc == 0 {
		gc = w.now + 86400
	}
	res, err := w.tx.ExecContext(bgCtx, `
		INSERT INTO wc_overrides(jid,mid,author,ts,kind,body,expires,gc)
		SELECT ?1,?2,?3,?4,?5,?6,?7,?8
		WHERE NOT EXISTS (SELECT 1 FROM wc_messages WHERE jid=?1 AND mid=?2)
		  AND NOT EXISTS (SELECT 1 FROM wc_expired WHERE jid=?1 AND mid=?2 AND author=?3)
		ON CONFLICT(jid,mid,author) DO UPDATE SET
			ts=excluded.ts,kind=excluded.kind,body=excluded.body,expires=excluded.expires,gc=excluded.gc
		WHERE kind<>'deleted' AND (excluded.kind='deleted' OR ts<excluded.ts)
	`, jid, m.ID, change.author, change.ts, change.kind, change.body, change.expires, gc)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		w.addedOverride = true
		if gc > 0 {
			w.scope.expiry = true
		}
	}
	return nil
}

func (w *writer) applyChange(change mutation) (bool, error) {
	result, err := w.tx.ExecContext(bgCtx, `
		UPDATE wc_messages SET
			body=?1, kind=?2,
			reply_to=CASE WHEN ?2='deleted' THEN '' ELSE reply_to END,
			edited_at=CASE WHEN ?2='deleted' THEN 0 ELSE ?3 END,
			expires=CASE WHEN ?4>0 AND (expires=0 OR ?4<expires) THEN ?4 ELSE expires END
		WHERE jid=?5 AND mid=?6 AND kind<>'deleted' AND (?2='deleted' OR edited_at<?3)
			AND ((?7='' AND ?2='deleted') OR ?7=author)
	`, change.body, change.kind, change.ts, change.expires, change.jid, change.mid, change.author)
	if err != nil {
		return false, err
	}
	n, err := result.RowsAffected()
	return n > 0, err
}

func (w *writer) resolveOverrides() error {
	if w.firstSeq == 0 {
		return nil
	}
	if w.store != nil && !w.store.maybeHasOverrides() && !w.addedOverride {
		return nil
	}
	var pending bool
	if err := w.tx.QueryRowContext(bgCtx, "SELECT EXISTS(SELECT 1 FROM wc_overrides)").Scan(&pending); err != nil {
		return err
	}
	if !pending {
		w.overridesEmpty = true
		return nil
	}
	rows, err := w.tx.QueryContext(bgCtx, `
		SELECT o.jid,o.mid,o.author,o.ts,o.kind,o.body,o.expires
		FROM wc_messages m JOIN wc_overrides o ON m.jid=o.jid AND m.mid=o.mid
		WHERE m.seq>=? AND (o.gc=0 OR o.gc>unixepoch())
	`, w.firstSeq)
	if err != nil {
		return err
	}
	var changes []mutation
	for rows.Next() {
		var d mutation
		if err := rows.Scan(&d.jid, &d.mid, &d.author, &d.ts, &d.kind, &d.body, &d.expires); err != nil {
			rows.Close()
			return err
		}
		changes = append(changes, d)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return err
	}
	rows.Close()
	if len(changes) == 0 {
		return nil
	}
	for _, change := range changes {
		if updated, err := w.applyChange(change); err != nil {
			return err
		} else if updated {
			w.scope.chatsList = true
			w.scope.addChatJID(change.jid)
			w.scope.addMsgJID(change.jid)
			w.scope.globalSearch = true
			w.markPreviewDirty(change.jid)
		}
		if _, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE jid=? AND mid=?", change.jid, change.mid); err != nil {
			return err
		}
		w.scope.expiry = true
	}
	var remaining bool
	if err := w.tx.QueryRowContext(bgCtx, "SELECT EXISTS(SELECT 1 FROM wc_overrides)").Scan(&remaining); err != nil {
		return err
	}
	if !remaining {
		w.overridesEmpty = true
	}
	return nil
}

// An already-expired replay can arrive before the first full history batch.
// Record its identity without writing the body or a display name to SQLite.
func (w *writer) expire(m model.Message) error {
	author := "peer:" + m.SenderID
	if m.FromMe {
		author = "self"
	}
	if _, err := w.tx.ExecContext(bgCtx, "INSERT OR IGNORE INTO wc_expired(jid,mid,author) VALUES(?,?,?)", m.ChatID, m.ID, author); err != nil {
		return err
	}
	res, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_messages WHERE jid=? AND mid=? AND author=?", m.ChatID, m.ID, author)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n > 0 {
		w.scope.chatsList = true
		w.scope.addChatJID(m.ChatID)
		w.scope.addMsgJID(m.ChatID)
		w.scope.globalSearch = true
		w.scope.expiry = true
		w.markPreviewDirty(m.ChatID)
	}
	res2, err := w.tx.ExecContext(bgCtx, "DELETE FROM wc_overrides WHERE jid=? AND mid=? AND author=?", m.ChatID, m.ID, author)
	if err != nil {
		return err
	}
	if n, _ := res2.RowsAffected(); n > 0 {
		w.scope.expiry = true
	}
	return nil
}
