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

// Precomputed multi-row INSERT statements keep SQLite's statement cache warm
// while collapsing hundreds of FTS4 segment flushes into a single write.
var (
	msgInsertChunks = [...]int{500, 128, 32, 8, 1}
	msgInsertSQL    = func() map[int]string {
		const ph = "(?,?,?,?,?,?,?,?,?,?,?)"
		m := make(map[int]string, len(msgInsertChunks))
		for _, n := range msgInsertChunks {
			m[n] = "INSERT INTO wc_messages(jid,mid,sender_id,sender,mine,ts,kind,body,status,reply_to,expires) VALUES " +
				strings.Repeat(ph+",", n-1) + ph + " ON CONFLICT(jid,mid) DO NOTHING"
		}
		return m
	}()

	chatUpsertChunks = [...]int{64, 16, 4, 1}
	chatUpsertSQL    = func() map[int]string {
		const ph = "(?,?,?,?,?,?,?,?,?,?,?)"
		const tail = ` ON CONFLICT(jid) DO UPDATE SET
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
		WHERE locked=0`
		m := make(map[int]string, len(chatUpsertChunks))
		for _, n := range chatUpsertChunks {
			m[n] = "INSERT INTO wc_chats(jid,name,name_rank,search_name,is_group,visible,last_ts,unread,timer,timer_version,history_ts) VALUES " +
				strings.Repeat(ph+",", n-1) + ph + tail
		}
		return m
	}()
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
	hasPreview          bool
	previewTS           int64
	previewExp          int64
	preview             string
}

func formatPreview(kind, body string) string {
	if kind == "deleted" {
		return "[Mensaje eliminado]"
	}
	if body == "" {
		return "[" + kind + "]"
	}
	if len(body) <= 160 {
		return body
	}
	n := 0
	for i := range body {
		if n == 160 {
			return body[:i]
		}
		n++
	}
	return body
}

func (s *chatState) recordInsert(m model.Message, history bool) {
	s.dirty = true
	s.latest = max(s.latest, m.Timestamp)
	if !history && !m.FromMe && m.Timestamp >= s.read {
		s.added++
	}
	if !s.hasPreview || m.Timestamp >= s.previewTS {
		s.hasPreview = true
		s.previewTS = m.Timestamp
		s.previewExp = m.ExpiresAt
		s.preview = formatPreview(m.Kind, m.Text)
	}
}

func newWriter(ctx context.Context, tx *sql.Tx) *writer {
	return &writer{
		ctx: ctx, tx: tx, now: time.Now().Unix(),
		aliases: make(map[string]string, 8), chats: make(map[string]*chatState, 8),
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
		if state.hasPreview {
			if _, err := w.tx.ExecContext(w.ctx, `
				UPDATE wc_chats SET
					visible=1,
					last_ts=max(last_ts,?1),
					unread=unread+?2,
					preview=CASE WHEN (preview_dirty=0 AND ?3>=preview_ts) OR (preview_dirty=1 AND ?3>=max(preview_ts,last_ts)) THEN ?4 ELSE preview END,
					preview_ts=CASE WHEN (preview_dirty=0 AND ?3>=preview_ts) OR (preview_dirty=1 AND ?3>=max(preview_ts,last_ts)) THEN ?3 ELSE preview_ts END,
					preview_exp=CASE WHEN (preview_dirty=0 AND ?3>=preview_ts) OR (preview_dirty=1 AND ?3>=max(preview_ts,last_ts)) THEN ?5 ELSE preview_exp END,
					preview_dirty=CASE WHEN (preview_dirty=0 AND ?3>=preview_ts) OR (preview_dirty=1 AND ?3>=max(preview_ts,last_ts)) THEN 0 ELSE preview_dirty END
				WHERE jid=?6 AND locked=0
			`, state.latest, state.added, state.previewTS, state.preview, state.previewExp, jid); err != nil {
				return err
			}
		} else {
			if _, err := w.tx.ExecContext(w.ctx, `
				UPDATE wc_chats SET visible=1,last_ts=max(last_ts,?),unread=unread+? WHERE jid=? AND locked=0
			`, state.latest, state.added, jid); err != nil {
				return err
			}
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
		if err := w.metadataBatch(batch.Contacts, false, false); err != nil {
			return err
		}
		if err := w.metadataBatch(batch.Chats, true, batch.History); err != nil {
			return err
		}
		if err := w.addBatch(batch.Messages, batch.History); err != nil {
			return err
		}
		if err := w.finish(); err != nil {
			return err
		}
		for _, m := range batch.Messages {
			if m.Edited || m.Kind == "deleted" {
				if err := w.mutate(m); err != nil {
					return err
				}
			} else if m.Media != nil {
				if err := w.attachMedia(m); err != nil {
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

func (w *writer) metadataBatch(chats []model.Chat, visible, history bool) error {
	if len(chats) == 0 {
		return nil
	}
	if len(chats) == 1 {
		return w.metadata(chats[0], visible, history)
	}
	args := make([]any, 0, min(len(chats), 64)*11)
	i := 0
	for i < len(chats) {
		rem := len(chats) - i
		chunk := 1
		for _, n := range chatUpsertChunks {
			if rem >= n {
				chunk = n
				break
			}
		}
		args = args[:0]
		for _, c := range chats[i : i+chunk] {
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
			historyTS := int64(-1)
			if history {
				historyTS = max(c.Timestamp, 0)
			} else {
				c.Unread = 0
			}
			args = append(args, jid, c.Name, c.NamePriority, model.FoldSearch(c.Name),
				c.Group || strings.HasSuffix(jid, "@g.us"), visible,
				max(c.Timestamp, 0), max(c.Unread, 0), c.Expiration, c.TimerVersion, historyTS)
		}
		if _, err := w.tx.ExecContext(w.ctx, chatUpsertSQL[chunk], args...); err != nil {
			return err
		}
		i += chunk
	}
	return nil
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
	_, err = w.tx.ExecContext(w.ctx, chatUpsertSQL[1],
		jid, c.Name, c.NamePriority, model.FoldSearch(c.Name), c.Group || strings.HasSuffix(jid, "@g.us"), visible,
		max(c.Timestamp, 0), max(c.Unread, 0), c.Expiration, c.TimerVersion, historyTS)
	return err
}

type msgKey struct {
	jid, mid string
}

type preparedMsg struct {
	m      model.Message
	state  *chatState
	status int
}

func (w *writer) addBatch(msgs []model.Message, history bool) error {
	if len(msgs) == 0 {
		return nil
	}
	if len(msgs) == 1 {
		m := msgs[0]
		if m.Edited || m.Kind == "deleted" {
			return nil
		}
		_, _, err := w.add(m, history)
		return err
	}
	pending := make([]preparedMsg, 0, min(len(msgs), 500))
	seen := make(map[msgKey]struct{}, min(len(msgs), 500))
	args := make([]any, 0, min(len(msgs), 500)*11)

	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := w.insertChunked(pending, history, &args)
		pending = pending[:0]
		clear(seen)
		return err
	}

	for _, m := range msgs {
		if m.Edited || m.Kind == "deleted" {
			continue
		}
		if !validID(m.ID) || m.Timestamp < 0 || m.ExpiresAt < 0 {
			return model.ErrInvalid
		}
		var err error
		m.ChatID, err = w.resolve(m.ChatID)
		if err != nil {
			return err
		}
		state, err := w.state(m.ChatID)
		if err != nil {
			return err
		}
		if state.locked || m.Timestamp <= state.cleared {
			continue
		}
		if m.ExpiresAt == 0 && state.timer > 0 && m.Timestamp >= state.timerVersion {
			if m.Timestamp > math.MaxInt64-state.timer {
				return model.ErrInvalid
			}
			m.ExpiresAt = m.Timestamp + state.timer
		}
		if m.SenderID != "" {
			m.SenderID, err = w.resolve(m.SenderID)
			if err != nil {
				return err
			}
		}
		if m.ExpiresAt > 0 && m.ExpiresAt <= w.now {
			if err := flushPending(); err != nil {
				return err
			}
			if err := w.expire(m); err != nil {
				return err
			}
			continue
		}
		if m.Kind == "" {
			m.Kind = "text"
		}
		status := rank(m.Status)
		key := msgKey{m.ChatID, m.ID}
		if _, dup := seen[key]; dup {
			if err := flushPending(); err != nil {
				return err
			}
			if _, _, err := w.insertPrepared(preparedMsg{m: m, state: state, status: status}, history); err != nil {
				return err
			}
			continue
		}
		seen[key] = struct{}{}
		pending = append(pending, preparedMsg{m: m, state: state, status: status})
		if len(pending) == 500 {
			if err := flushPending(); err != nil {
				return err
			}
		}
	}
	return flushPending()
}

func (w *writer) insertChunked(items []preparedMsg, history bool, argsBuf *[]any) error {
	i := 0
	for i < len(items) {
		rem := len(items) - i
		chunk := 1
		for _, n := range msgInsertChunks {
			if rem >= n {
				chunk = n
				break
			}
		}
		if chunk == 1 {
			if _, _, err := w.insertPrepared(items[i], history); err != nil {
				return err
			}
			i++
			continue
		}
		slice := items[i : i+chunk]
		var prevMax int64
		if err := w.tx.QueryRowContext(w.ctx, "SELECT coalesce(max(seq),0) FROM wc_messages").Scan(&prevMax); err != nil {
			return err
		}
		args := (*argsBuf)[:0]
		for _, it := range slice {
			m := it.m
			args = append(args, m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt)
		}
		*argsBuf = args
		result, err := w.tx.ExecContext(w.ctx, msgInsertSQL[chunk], args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		switch inserted {
		case int64(chunk):
			if w.firstSeq == 0 {
				w.firstSeq = prevMax + 1
			}
			for _, it := range slice {
				it.state.recordInsert(it.m, history)
			}
		case 0:
			for _, it := range slice {
				if it.m.FromMe || it.m.ExpiresAt > 0 {
					if err := w.updateExisting(it.m, it.state, it.status); err != nil {
						return err
					}
				}
			}
		default:
			rows, err := w.tx.QueryContext(w.ctx, "SELECT seq,jid,mid FROM wc_messages WHERE seq>?", prevMax)
			if err != nil {
				return err
			}
			added := make(map[msgKey]struct{}, inserted)
			for rows.Next() {
				var seq int64
				var jid, mid string
				if err := rows.Scan(&seq, &jid, &mid); err != nil {
					rows.Close()
					return err
				}
				if w.firstSeq == 0 {
					w.firstSeq = seq
				}
				added[msgKey{jid, mid}] = struct{}{}
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, it := range slice {
				if _, ok := added[msgKey{it.m.ChatID, it.m.ID}]; ok {
					it.state.recordInsert(it.m, history)
				} else if it.m.FromMe || it.m.ExpiresAt > 0 {
					if err := w.updateExisting(it.m, it.state, it.status); err != nil {
						return err
					}
				}
			}
		}
		i += chunk
	}
	return nil
}

func (w *writer) updateExisting(m model.Message, state *chatState, status int) error {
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
		return err
	}
	if changed, _ := result.RowsAffected(); changed > 0 && m.FromMe && status >= rank("sent") {
		state.dirty = true
		state.latest = max(state.latest, m.Timestamp)
	}
	return nil
}

func (w *writer) insertPrepared(it preparedMsg, history bool) (model.Message, bool, error) {
	m := it.m
	result, err := w.tx.ExecContext(w.ctx, msgInsertSQL[1],
		m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt)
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
		if err := w.updateExisting(m, it.state, it.status); err != nil {
			return model.Message{}, false, err
		}
		return m, false, nil
	}
	if w.firstSeq == 0 {
		w.firstSeq, err = result.LastInsertId()
		if err != nil {
			return model.Message{}, false, err
		}
	}
	it.state.recordInsert(m, history)
	return m, true, nil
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
	return w.insertPrepared(preparedMsg{m: m, state: state, status: rank(m.Status)}, history)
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
