package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// One writer spans an entire batch. Resolve each distinct JID only once and
// update chat ordering once per chat, including during large initial imports.
type writer struct {
	ctx      context.Context
	tx       *sql.Tx
	now      int64
	aliases  map[string]string
	chats    map[string]*chatState
	firstSeq int64
}

type chatState struct {
	locked              bool
	cleared, read       int64
	timer, timerVersion int64
	latest              int64
	added               int
	dirty               bool
}

func newWriter(ctx context.Context, tx *sql.Tx) *writer {
	return &writer{
		ctx: ctx, tx: tx, now: time.Now().Unix(),
		aliases: make(map[string]string), chats: make(map[string]*chatState),
	}
}

func (w *writer) resolve(id string) (string, error) {
	if target, ok := w.aliases[id]; ok {
		return target, nil
	}
	target, err := canonical(w.ctx, w.tx, id)
	if err == nil {
		w.aliases[id] = target
	}
	return target, err
}

func (w *writer) ensure(jid string) error {
	_, err := w.tx.ExecContext(w.ctx, "INSERT INTO wc_chats(jid,is_group) VALUES(?,?) ON CONFLICT DO NOTHING", jid, strings.HasSuffix(jid, "@g.us"))
	return err
}

func (w *writer) state(jid string) (*chatState, error) {
	if state, ok := w.chats[jid]; ok {
		return state, nil
	}
	state := &chatState{read: -1, cleared: -1}
	err := w.tx.QueryRowContext(w.ctx, `
		SELECT locked<>0,clear_ts,read_ts,coalesce(timer,0),timer_version,last_ts FROM wc_chats WHERE jid=?
	`, jid).Scan(&state.locked, &state.cleared, &state.read, &state.timer, &state.timerVersion, &state.latest)
	if errors.Is(err, sql.ErrNoRows) {
		err = w.ensure(jid)
	}
	if err != nil {
		return nil, err
	}
	w.chats[jid] = state
	return state, nil
}

func (w *writer) finish() error {
	for jid, state := range w.chats {
		if !state.dirty {
			continue
		}
		if _, err := w.tx.ExecContext(w.ctx, `
			UPDATE wc_chats SET visible=1,last_ts=max(last_ts,?),unread=unread+? WHERE jid=? AND locked=0
		`, state.latest, state.added, jid); err != nil {
			return err
		}
	}
	return w.resolveOverrides()
}

// Apply treats one protocol event or history batch as an all-or-nothing unit.
// Privacy controls run before contacts, originals, edits and receipts.
func (s *Store) Apply(ctx context.Context, batch model.Batch) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		w := newWriter(ctx, tx)
		if err := w.mergeAliases(batch.Aliases); err != nil {
			return err
		}
		if err := w.setLocks(batch.Locked, 1); err != nil {
			return err
		}
		if err := w.setLocks(batch.Restricted, 2); err != nil {
			return err
		}
		for id, before := range batch.ClearBefore {
			jid, err := w.resolve(id)
			if err != nil {
				return err
			}
			if err := w.clearBefore(jid, before); err != nil {
				return err
			}
		}
		for _, contact := range batch.Contacts {
			if err := w.metadata(contact, false, false); err != nil {
				return err
			}
		}
		for _, chat := range batch.Chats {
			if err := w.metadata(chat, true, batch.History); err != nil {
				return err
			}
		}
		for _, m := range batch.Messages {
			if m.Edited || m.Kind == "deleted" {
				continue
			}
			if _, _, err := w.add(m, batch.History); err != nil {
				return err
			}
		}
		if err := w.finish(); err != nil {
			return err
		}
		for _, m := range batch.Messages {
			if m.Edited || m.Kind == "deleted" {
				if err := w.mutate(m); err != nil {
					return err
				}
			}
		}
		for _, receipt := range batch.Receipts {
			if err := w.receipt(receipt); err != nil {
				return err
			}
		}
		for id, until := range batch.MarkRead {
			jid, err := w.resolve(id)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO wc_chats(jid,read_ts,read_seq) VALUES(?,?,(SELECT coalesce(max(seq),0) FROM wc_messages))
				ON CONFLICT(jid) DO UPDATE SET unread=0,read_ts=max(read_ts,excluded.read_ts),read_seq=excluded.read_seq
				WHERE locked=0 AND last_ts<=excluded.read_ts
			`, jid, until); err != nil {
				return err
			}
		}
		return nil
	})
}

func (w *writer) metadata(c model.Chat, visible, history bool) error {
	jid, err := w.resolve(c.ID)
	if err != nil {
		return err
	}
	if !visible {
		c.Timestamp, c.Unread, c.Expiration, c.TimerVersion = 0, 0, nil, 0
	}
	c.Name = strings.TrimSpace(c.Name)
	if c.Name == "" {
		c.NamePriority = 0
	}
	// History can initialize a badge, but cannot undo a local read or
	// increment it again on a replay. Live counts come only from new rows.
	historyTS := int64(-1)
	if history {
		historyTS = max(c.Timestamp, 0)
	} else {
		c.Unread = 0
	}
	_, err = w.tx.ExecContext(w.ctx, `
		INSERT INTO wc_chats(jid,name,name_rank,search_name,is_group,visible,last_ts,unread,timer,timer_version,history_ts)
		VALUES(?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(jid) DO UPDATE SET
			name=CASE WHEN excluded.name<>'' AND excluded.name_rank>=name_rank THEN excluded.name ELSE name END,
			search_name=CASE WHEN excluded.name<>'' AND excluded.name_rank>=name_rank THEN excluded.search_name ELSE search_name END,
			name_rank=max(name_rank,excluded.name_rank),
			is_group=max(is_group,excluded.is_group),
			visible=max(visible,excluded.visible),
			last_ts=max(last_ts,excluded.last_ts),
			history_ts=max(history_ts,excluded.history_ts),
			unread=CASE WHEN excluded.history_ts>max(history_ts,clear_ts,read_ts) AND excluded.last_ts>=last_ts
				THEN max(unread,excluded.unread) ELSE unread END,
			timer=CASE WHEN excluded.timer IS NOT NULL AND excluded.timer_version>=timer_version THEN excluded.timer ELSE timer END,
			timer_version=CASE WHEN excluded.timer IS NOT NULL THEN max(timer_version,excluded.timer_version) ELSE timer_version END
		WHERE locked=0
	`, jid, c.Name, c.NamePriority, model.FoldSearch(c.Name), c.Group || strings.HasSuffix(jid, "@g.us"), visible,
		max(c.Timestamp, 0), max(c.Unread, 0), c.Expiration, c.TimerVersion, historyTS)
	return err
}

func (w *writer) add(m model.Message, history bool) (model.Message, bool, error) {
	if !validID(m.ID) || m.Timestamp < 0 || m.ExpiresAt < 0 {
		return model.Message{}, false, model.ErrInvalid
	}
	var err error
	m.ChatID, err = w.resolve(m.ChatID)
	if err != nil {
		return model.Message{}, false, err
	}
	state, err := w.state(m.ChatID)
	if err != nil {
		return model.Message{}, false, err
	}
	if state.locked || m.Timestamp <= state.cleared {
		return model.Message{}, false, nil
	}
	if m.ExpiresAt == 0 && state.timer > 0 && m.Timestamp >= state.timerVersion {
		if m.Timestamp > math.MaxInt64-state.timer {
			return model.Message{}, false, model.ErrInvalid
		}
		m.ExpiresAt = m.Timestamp + state.timer
	}
	if m.SenderID != "" {
		m.SenderID, err = w.resolve(m.SenderID)
		if err != nil {
			return model.Message{}, false, err
		}
	}
	if m.ExpiresAt > 0 && m.ExpiresAt <= w.now {
		// A more complete sync may supply a timer missing on a previous copy.
		return model.Message{}, false, w.expire(m)
	}
	if m.Kind == "" {
		m.Kind = "text"
	}
	status := rank(m.Status)
	result, err := w.tx.ExecContext(w.ctx, `
		INSERT INTO wc_messages(jid,mid,sender_id,sender,mine,ts,kind,body,status,reply_to,expires)
		VALUES(?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(jid,mid) DO NOTHING
	`, m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, status, m.ReplyTo, m.ExpiresAt)
	if err != nil {
		return model.Message{}, false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return model.Message{}, false, err
	}
	if inserted == 0 {
		if !m.FromMe && m.ExpiresAt == 0 {
			return m, false, nil
		}
		// An outgoing echo can confirm a pending dispatch. Never overwrite
		// content on replay, roll a receipt back, or extend an existing timer.
		result, err := w.tx.ExecContext(w.ctx, `
			UPDATE wc_messages SET
				ts=CASE WHEN mine=1 AND status BETWEEN 1 AND 3 AND ?1>=4 THEN ?2 ELSE ts END,
				status=max(status,?1),
				expires=CASE WHEN ?3>0 AND (expires=0 OR ?3<expires) THEN ?3 ELSE expires END
			WHERE jid=?4 AND mid=?5 AND mine=?6 AND (mine=1 OR sender_id=?7)
				AND (status<?1 OR (?3>0 AND (expires=0 OR ?3<expires)))
		`, status, m.Timestamp, m.ExpiresAt, m.ChatID, m.ID, m.FromMe, m.SenderID)
		if err != nil {
			return model.Message{}, false, err
		}
		if changed, _ := result.RowsAffected(); changed > 0 && m.FromMe && status >= rank("sent") {
			state.dirty = true
			state.latest = max(state.latest, m.Timestamp)
		}
		return m, false, nil
	}
	if w.firstSeq == 0 {
		w.firstSeq, err = result.LastInsertId()
		if err != nil {
			return model.Message{}, false, err
		}
	}
	state.dirty = true
	state.latest = max(state.latest, m.Timestamp)
	if !history && !m.FromMe && m.Timestamp >= state.read {
		state.added++
	}
	return m, true, nil
}

func (w *writer) receipt(receipt model.Receipt) error {
	status := rank(receipt.Status)
	if status == 0 {
		return model.ErrInvalid
	}
	jid, err := w.resolve(receipt.ChatID)
	if err != nil {
		return err
	}
	for _, mid := range receipt.IDs {
		if _, err := w.tx.ExecContext(w.ctx, `
			UPDATE wc_messages SET status=?1 WHERE jid=?2 AND mid=?3 AND mine=1 AND status<?1
		`, status, jid, mid); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) MarkRead(ctx context.Context, chatID string) error {
	return s.write(ctx, func(tx *sql.Tx) error {
		jid, err := canonical(ctx, tx, chatID)
		if err != nil {
			return err
		}
		var locked, visible bool
		err = tx.QueryRowContext(ctx, "SELECT locked<>0,visible FROM wc_chats WHERE jid=?", jid).Scan(&locked, &visible)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return model.ErrNotFound
		case err != nil:
			return err
		case locked:
			return model.ErrLocked
		case !visible:
			return model.ErrNotFound
		}
		// A later message can legitimately have the same second as the last
		// read one. Keep the sequence watermark for revoke/expiry accounting.
		_, err = tx.ExecContext(ctx, `
			UPDATE wc_chats SET unread=0,read_ts=max(read_ts,last_ts),
				read_seq=(SELECT coalesce(max(seq),0) FROM wc_messages)
			WHERE jid=?
		`, jid)
		return err
	})
}
