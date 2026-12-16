package store

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"strings"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// Lazily built multi-row INSERT/UPDATE statements keep SQLite's statement cache
// warm without incurring init-time allocations on short-lived CLI commands.
var (
	msgInsertChunks    = [...]int{500, 128, 32, 8, 1}
	msgInsertOnce      sync.Once
	msgInsertMap       map[int]string
	msgInsertMediaOnce sync.Once
	msgInsertMediaMap  map[int]string

	chatUpsertChunks = [...]int{64, 16, 4, 1}
	chatUpsertOnce   sync.Once
	chatUpsertMap    map[int]string

	mediaInsertChunks = [...]int{64, 32, 8, 4, 1}
	mediaInsertOnce   sync.Once
	mediaInsertMap    map[int]string

	receiptBuckets = [...]int{1, 4, 16, 64}
	receiptOnce    sync.Once
	receiptSQLMap  map[int]string
)

func msgInsertSQL(n int) string {
	msgInsertOnce.Do(func() {
		const ph = "(?,?,?,?,?,?,?,?,?,?,?)"
		m := make(map[int]string, len(msgInsertChunks))
		for _, k := range msgInsertChunks {
			m[k] = "INSERT INTO wc_messages(jid,mid,sender_id,sender,mine,ts,kind,body,status,reply_to,expires) VALUES " +
				strings.Repeat(ph+",", k-1) + ph + " ON CONFLICT(jid,mid) DO NOTHING"
		}
		msgInsertMap = m
	})
	return msgInsertMap[n]
}

func msgInsertMediaSQL(n int) string {
	msgInsertMediaOnce.Do(func() {
		const ph = "(?,?,?,?,?,?,?,?,?,?,?,?)"
		m := make(map[int]string, len(msgInsertChunks))
		for _, k := range msgInsertChunks {
			m[k] = "INSERT INTO wc_messages(jid,mid,sender_id,sender,mine,ts,kind,body,status,reply_to,expires,has_media) VALUES " +
				strings.Repeat(ph+",", k-1) + ph + " ON CONFLICT(jid,mid) DO NOTHING"
		}
		msgInsertMediaMap = m
	})
	return msgInsertMediaMap[n]
}

func chatUpsertSQL(n int) string {
	chatUpsertOnce.Do(func() {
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
		for _, k := range chatUpsertChunks {
			m[k] = "INSERT INTO wc_chats(jid,name,name_rank,search_name,is_group,visible,last_ts,unread,timer,timer_version,history_ts) VALUES " +
				strings.Repeat(ph+",", k-1) + ph + tail
		}
		chatUpsertMap = m
	})
	return chatUpsertMap[n]
}

func mediaInsertSQL(n int) string {
	mediaInsertOnce.Do(func() {
		const ph = "(?,?,?)"
		m := make(map[int]string, len(mediaInsertChunks))
		for _, k := range mediaInsertChunks {
			m[k] = "INSERT INTO wc_media(seq,thumbnail,download) VALUES " +
				strings.Repeat(ph+",", k-1) + ph + " ON CONFLICT(seq) DO NOTHING"
		}
		mediaInsertMap = m
	})
	return mediaInsertMap[n]
}

func receiptUpdateSQL(n int) string {
	receiptOnce.Do(func() {
		m := make(map[int]string, len(receiptBuckets))
		m[1] = "UPDATE wc_messages SET status=?1 WHERE jid=?2 AND mid=?3 AND mine=1 AND status<?1"
		for _, k := range receiptBuckets[1:] {
			m[k] = "UPDATE wc_messages SET status=?1 WHERE jid=?2 AND mine=1 AND status<?1 AND mid IN (" +
				strings.Repeat("?,", k-1) + "?)"
		}
		receiptSQLMap = m
	})
	return receiptSQLMap[n]
}

type pendingMediaItem struct {
	seq       int64
	thumbnail []byte
	download  []byte
}

// One writer spans an entire batch. Resolve each distinct JID only once and
// update chat ordering once per chat, including during large initial imports.
type writer struct {
	ctx   context.Context
	store *Store
	tx    *sql.Tx
	now   int64

	aliases      map[string]string
	aliasesDirty bool

	chats map[string]*chatState

	firstSeq     int64
	maxSeq       int64
	maxSeqLoaded bool

	pendingMedia []pendingMediaItem
	mediaHandled []bool

	previewDirtyChats map[string]struct{}

	addedOverride  bool
	overridesEmpty bool

	scope writeScope
}

type chatState struct {
	locked              bool
	cleared, read       int64
	timer, timerVersion int64
	latest              int64
	added               int
	dirty               bool
	inserted            bool
	hasExpiry           bool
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

func hasValidMedia(m model.Message) bool {
	return (m.Kind == "image" || m.Kind == "sticker") && m.Media != nil &&
		(len(m.Media.Thumbnail) > 0 || len(m.Media.Download) > 0)
}

func (s *chatState) recordInsert(m model.Message, history bool) {
	s.dirty = true
	s.inserted = true
	if m.ExpiresAt > 0 {
		s.hasExpiry = true
	}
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

func newWriter(ctx context.Context, store *Store, tx *sql.Tx) (*writer, error) {
	aliases, err := store.ensureWriteAliases(tx)
	if err != nil {
		return nil, err
	}
	return &writer{
		ctx:     ctx,
		store:   store,
		tx:      tx,
		now:     time.Now().Unix(),
		aliases: aliases,
		chats:   make(map[string]*chatState, 8),
	}, nil
}

func (w *writer) resolve(id string) (string, error) {
	if !validID(id) {
		return "", model.ErrInvalid
	}
	if len(w.aliases) > 0 {
		if target, ok := w.aliases[id]; ok {
			return target, nil
		}
	}
	return id, nil
}

func (w *writer) ensure(jid string) error {
	_, err := w.tx.ExecContext(bgCtx, "INSERT INTO wc_chats(jid,is_group) VALUES(?,?) ON CONFLICT DO NOTHING", jid, strings.HasSuffix(jid, "@g.us"))
	return err
}

func (w *writer) state(jid string) (*chatState, error) {
	if state, ok := w.chats[jid]; ok {
		return state, nil
	}
	state := &chatState{read: -1, cleared: -1}
	err := w.tx.QueryRowContext(bgCtx, `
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

func (w *writer) markPreviewDirty(jid string) {
	if jid == "" {
		return
	}
	if w.previewDirtyChats == nil {
		w.previewDirtyChats = make(map[string]struct{}, 4)
	}
	w.previewDirtyChats[jid] = struct{}{}
}

func (w *writer) recordInsertedMedia(seq int64, batchIdx int, media *model.Media, totalMsgs int) {
	if w.pendingMedia == nil && w.store != nil && cap(w.store.writeMedia) > 0 {
		w.pendingMedia = w.store.writeMedia[:0]
	}
	w.pendingMedia = append(w.pendingMedia, pendingMediaItem{
		seq:       seq,
		thumbnail: media.Thumbnail,
		download:  media.Download,
	})
	if batchIdx >= 0 && batchIdx < totalMsgs {
		if w.mediaHandled == nil {
			if w.store != nil && cap(w.store.writeMediaHandled) >= totalMsgs {
				w.mediaHandled = w.store.writeMediaHandled[:totalMsgs]
				clear(w.mediaHandled)
			} else {
				w.mediaHandled = make([]bool, totalMsgs)
			}
		}
		w.mediaHandled[batchIdx] = true
	}
}

func (w *writer) isMediaHandled(batchIdx int) bool {
	return batchIdx >= 0 && batchIdx < len(w.mediaHandled) && w.mediaHandled[batchIdx]
}

func (w *writer) releaseBuffers() {
	if w.store == nil {
		return
	}
	if cap(w.pendingMedia) > 0 {
		clear(w.pendingMedia[:cap(w.pendingMedia)])
		w.store.writeMedia = w.pendingMedia[:0]
		w.pendingMedia = nil
	}
	if cap(w.mediaHandled) > 0 && cap(w.mediaHandled) <= 4096 {
		clear(w.mediaHandled)
		w.store.writeMediaHandled = w.mediaHandled[:0]
		w.mediaHandled = nil
	}
}

func (w *writer) flushMedia() error {
	if len(w.pendingMedia) == 0 {
		return nil
	}
	var argsBuf [64 * 3]any
	i := 0
	for i < len(w.pendingMedia) {
		rem := len(w.pendingMedia) - i
		chunk := 1
		for _, n := range mediaInsertChunks {
			if rem >= n {
				chunk = n
				break
			}
		}
		args := argsBuf[:0]
		for _, item := range w.pendingMedia[i : i+chunk] {
			args = append(args, item.seq, item.thumbnail, item.download)
		}
		if _, err := w.tx.ExecContext(bgCtx, mediaInsertSQL(chunk), args...); err != nil {
			return err
		}
		i += chunk
	}
	clear(w.pendingMedia)
	w.pendingMedia = w.pendingMedia[:0]
	return nil
}

func (w *writer) finish() error {
	if err := w.flushMedia(); err != nil {
		return err
	}
	for jid, state := range w.chats {
		if state.inserted {
			w.scope.chatsList = true
			w.scope.addChatJID(jid)
			w.scope.addMsgJID(jid)
			if state.hasExpiry {
				w.scope.expiry = true
			}
		}
		if err := w.flushChat(jid, state); err != nil {
			return err
		}
	}
	return w.resolveOverrides()
}

func (w *writer) flushChat(jid string, state *chatState) error {
	if !state.dirty {
		return nil
	}
	if state.hasPreview {
		if _, err := w.tx.ExecContext(bgCtx, `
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
		if _, err := w.tx.ExecContext(bgCtx, `
			UPDATE wc_chats SET visible=1,last_ts=max(last_ts,?),unread=unread+? WHERE jid=? AND locked=0
		`, state.latest, state.added, jid); err != nil {
			return err
		}
	}
	state.added, state.hasPreview, state.dirty = 0, false, false
	return nil
}

func (w *writer) refreshDirtyPreviews() error {
	for jid := range w.previewDirtyChats {
		// A later copy can change the timestamp or expiry of a candidate
		// chosen before the batch was flushed, even with preview_dirty=0.
		var kind, body string
		var pTS, pExp int64
		err := w.tx.QueryRowContext(bgCtx, `
			SELECT kind,body,ts,expires FROM wc_messages
			WHERE jid=? AND (expires=0 OR expires>unixepoch())
			ORDER BY ts DESC,seq DESC LIMIT 1
		`, jid).Scan(&kind, &body, &pTS, &pExp)
		var preview string
		if errors.Is(err, sql.ErrNoRows) {
			preview, pTS, pExp = "", 0, 0
		} else if err != nil {
			return err
		} else {
			preview = formatPreview(kind, body)
		}
		if _, err := w.tx.ExecContext(bgCtx, `
			UPDATE wc_chats SET preview=?,preview_ts=?,preview_exp=?,preview_dirty=0 WHERE jid=? AND locked=0
		`, preview, pTS, pExp, jid); err != nil {
			return err
		}
	}
	return nil
}

// Apply treats one protocol event or history batch as an all-or-nothing unit.
// Privacy controls run before contacts, originals, edits and receipts.
func (s *Store) Apply(ctx context.Context, batch model.Batch) error {
	return s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		w, err := newWriter(ctx, s, tx)
		if err != nil {
			return writeScope{}, nil, err
		}
		defer w.releaseBuffers()
		if err := w.mergeAliases(batch.Aliases); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.setLocks(batch.Locked, 1); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.setLocks(batch.Restricted, 2); err != nil {
			return writeScope{}, nil, err
		}
		for id, before := range batch.ClearBefore {
			jid, err := w.resolve(id)
			if err != nil {
				return writeScope{}, nil, err
			}
			if err := w.clearBefore(jid, before); err != nil {
				return writeScope{}, nil, err
			}
		}
		if err := w.metadataBatch(batch.Contacts, false, false); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.metadataBatch(batch.Chats, true, batch.History); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.addBatch(batch.Messages, batch.History); err != nil {
			return writeScope{}, nil, err
		}
		if err := w.finish(); err != nil {
			return writeScope{}, nil, err
		}
		for idx, m := range batch.Messages {
			if m.Edited || m.Kind == "deleted" {
				if err := w.mutate(m); err != nil {
					return writeScope{}, nil, err
				}
			} else if m.Media != nil && !w.isMediaHandled(idx) {
				if err := w.attachMedia(m); err != nil {
					return writeScope{}, nil, err
				}
			}
		}
		for _, receipt := range batch.Receipts {
			if err := w.receipt(receipt); err != nil {
				return writeScope{}, nil, err
			}
		}
		for id, until := range batch.MarkRead {
			jid, err := w.resolve(id)
			if err != nil {
				return writeScope{}, nil, err
			}
			res, err := tx.ExecContext(bgCtx, `
				INSERT INTO wc_chats(jid,read_ts,read_seq) VALUES(?,?,(SELECT coalesce(max(seq),0) FROM wc_messages))
				ON CONFLICT(jid) DO UPDATE SET unread=0,read_ts=max(read_ts,excluded.read_ts),read_seq=excluded.read_seq
				WHERE locked=0 AND last_ts<=excluded.read_ts
			`, jid, until)
			if err != nil {
				return writeScope{}, nil, err
			}
			if n, _ := res.RowsAffected(); n > 0 {
				w.scope.chatsList = true
				w.scope.addChatJID(jid)
			}
		}
		if err := w.refreshDirtyPreviews(); err != nil {
			return writeScope{}, nil, err
		}
		ext := s.epoch.extGen.Load()
		return w.scope, func() {
			if w.aliasesDirty {
				s.writeAliases = w.aliases
				s.writeAliasesLoaded = true
				s.writeAliasesExt = ext
			}
			if w.addedOverride {
				s.hasOverrides.Store(true)
			} else if w.overridesEmpty {
				s.setHasOverrides(false, ext)
			}
		}, nil
	})
}

func (w *writer) trackMetadataScope(jid string, c model.Chat, visible bool) {
	if c.Name != "" && c.NamePriority >= 3 {
		w.scope.meta = true
	}
	if visible || c.Name != "" {
		w.scope.chatsList = true
		w.scope.addChatJID(jid)
	}
	if visible && c.Expiration != nil {
		w.scope.expiry = true
	}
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
			w.trackMetadataScope(jid, c, visible)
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
		if _, err := w.tx.ExecContext(bgCtx, chatUpsertSQL(chunk), args...); err != nil {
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
	w.trackMetadataScope(jid, c, visible)
	// History can initialize a badge, but cannot undo a local read or
	// increment it again on a replay. Live counts come only from new rows.
	historyTS := int64(-1)
	if history {
		historyTS = max(c.Timestamp, 0)
	} else {
		c.Unread = 0
	}
	_, err = w.tx.ExecContext(bgCtx, chatUpsertSQL(1),
		jid, c.Name, c.NamePriority, model.FoldSearch(c.Name), c.Group || strings.HasSuffix(jid, "@g.us"), visible,
		max(c.Timestamp, 0), max(c.Unread, 0), c.Expiration, c.TimerVersion, historyTS)
	return err
}

type msgKey struct {
	jid, mid string
}

type preparedMsg struct {
	m        model.Message
	state    *chatState
	status   int
	hasMedia bool
	batchIdx int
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
		_, _, err := w.add(m, history, 0)
		return err
	}
	totalMsgs := len(msgs)
	capN := min(totalMsgs, 500)

	var pending []preparedMsg
	var seen map[msgKey]struct{}
	var args []any
	if w.store != nil {
		if cap(w.store.writePending) >= capN {
			pending = w.store.writePending[:0]
		} else {
			pending = make([]preparedMsg, 0, capN)
		}
		if w.store.writeSeen != nil {
			seen = w.store.writeSeen
			clear(seen)
		} else {
			seen = make(map[msgKey]struct{}, capN)
		}
		if cap(w.store.writeArgs) >= capN*11 {
			args = w.store.writeArgs[:0]
		} else {
			args = make([]any, 0, capN*11)
		}
		defer func() {
			clear(pending[:cap(pending)])
			w.store.writePending = pending[:0]
			clear(seen)
			w.store.writeSeen = seen
			clear(args[:cap(args)])
			w.store.writeArgs = args[:0]
		}()
	} else {
		pending = make([]preparedMsg, 0, capN)
		seen = make(map[msgKey]struct{}, capN)
		args = make([]any, 0, capN*11)
	}

	flushPending := func() error {
		if len(pending) == 0 {
			return nil
		}
		err := w.insertChunked(pending, history, totalMsgs, &args)
		clear(pending)
		pending = pending[:0]
		clear(seen)
		return err
	}

	for idx, m := range msgs {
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
			// A later copy can expire an original inserted earlier in this
			// batch. Publish its pending changes inside this transaction so
			// the delete cascades to its media and updates the badge/preview.
			if state.dirty {
				if err := w.flushMedia(); err != nil {
					return err
				}
				if err := w.flushChat(m.ChatID, state); err != nil {
					return err
				}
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
		hm := hasValidMedia(m)
		key := msgKey{m.ChatID, m.ID}
		if _, dup := seen[key]; dup {
			if err := flushPending(); err != nil {
				return err
			}
			if _, _, err := w.insertPrepared(preparedMsg{m: m, state: state, status: status, hasMedia: hm, batchIdx: idx}, history, totalMsgs); err != nil {
				return err
			}
			continue
		}
		seen[key] = struct{}{}
		pending = append(pending, preparedMsg{m: m, state: state, status: status, hasMedia: hm, batchIdx: idx})
		if len(pending) == 500 {
			if err := flushPending(); err != nil {
				return err
			}
		}
	}
	return flushPending()
}

func (w *writer) insertChunked(items []preparedMsg, history bool, totalMsgs int, argsBuf *[]any) error {
	if err := w.ctx.Err(); err != nil {
		return err
	}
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
			if _, _, err := w.insertPrepared(items[i], history, totalMsgs); err != nil {
				return err
			}
			i++
			continue
		}
		if !w.maxSeqLoaded {
			if err := w.tx.QueryRowContext(bgCtx, "SELECT coalesce(max(seq),0) FROM wc_messages").Scan(&w.maxSeq); err != nil {
				return err
			}
			w.maxSeqLoaded = true
		}
		prevMax := w.maxSeq
		slice := items[i : i+chunk]
		chunkHasMedia := false
		for _, it := range slice {
			if it.hasMedia {
				chunkHasMedia = true
				break
			}
		}
		args := (*argsBuf)[:0]
		var sqlStmt string
		if chunkHasMedia {
			sqlStmt = msgInsertMediaSQL(chunk)
			for _, it := range slice {
				m := it.m
				args = append(args, m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt, it.hasMedia)
			}
		} else {
			sqlStmt = msgInsertSQL(chunk)
			for _, it := range slice {
				m := it.m
				args = append(args, m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt)
			}
		}
		*argsBuf = args
		result, err := w.tx.ExecContext(bgCtx, sqlStmt, args...)
		if err != nil {
			return err
		}
		inserted, err := result.RowsAffected()
		if err != nil {
			return err
		}
		lastID, _ := result.LastInsertId()
		switch {
		case inserted == int64(chunk) && lastID-prevMax == int64(chunk):
			if w.firstSeq == 0 {
				w.firstSeq = prevMax + 1
			}
			w.maxSeq = lastID
			if chunkHasMedia {
				for idx, it := range slice {
					it.state.recordInsert(it.m, history)
					if it.hasMedia {
						w.recordInsertedMedia(prevMax+1+int64(idx), it.batchIdx, it.m.Media, totalMsgs)
					}
				}
			} else {
				for _, it := range slice {
					it.state.recordInsert(it.m, history)
				}
			}
		case inserted == 0:
			for _, it := range slice {
				if it.status > 0 || it.m.ExpiresAt > 0 {
					if err := w.updateExisting(it.m, it.state, it.status); err != nil {
						return err
					}
				}
			}
		default:
			rows, err := w.tx.QueryContext(bgCtx, "SELECT seq,jid,mid FROM wc_messages WHERE seq>?", prevMax)
			if err != nil {
				return err
			}
			added := make(map[msgKey]int64, inserted)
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
				if seq > w.maxSeq {
					w.maxSeq = seq
				}
				added[msgKey{jid, mid}] = seq
			}
			if err := rows.Err(); err != nil {
				rows.Close()
				return err
			}
			rows.Close()
			for _, it := range slice {
				if seq, ok := added[msgKey{it.m.ChatID, it.m.ID}]; ok {
					it.state.recordInsert(it.m, history)
					if it.hasMedia {
						w.recordInsertedMedia(seq, it.batchIdx, it.m.Media, totalMsgs)
					}
				} else if it.status > 0 || it.m.ExpiresAt > 0 {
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
	result, err := w.tx.ExecContext(bgCtx, `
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
	if changed, _ := result.RowsAffected(); changed > 0 {
		w.scope.addMsgJID(m.ChatID)
		if m.ExpiresAt > 0 {
			w.scope.expiry = true
		}
		if m.FromMe && status >= rank("sent") {
			state.dirty = true
			state.latest = max(state.latest, m.Timestamp)
		}
		if m.ExpiresAt > 0 || (m.FromMe && status >= rank("sent")) {
			w.scope.chatsList = true
			w.scope.addChatJID(m.ChatID)
			w.markPreviewDirty(m.ChatID)
		}
	}
	return nil
}

func (w *writer) insertPrepared(it preparedMsg, history bool, totalMsgs int) (model.Message, bool, error) {
	m := it.m
	var result sql.Result
	var err error
	if it.hasMedia {
		result, err = w.tx.ExecContext(bgCtx, msgInsertMediaSQL(1),
			m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt, true)
	} else {
		result, err = w.tx.ExecContext(bgCtx, msgInsertSQL(1),
			m.ChatID, m.ID, m.SenderID, m.Sender, m.FromMe, m.Timestamp, m.Kind, m.Text, it.status, m.ReplyTo, m.ExpiresAt)
	}
	if err != nil {
		return model.Message{}, false, err
	}
	inserted, err := result.RowsAffected()
	if err != nil {
		return model.Message{}, false, err
	}
	if inserted == 0 {
		if it.status > 0 || m.ExpiresAt > 0 {
			if err := w.updateExisting(m, it.state, it.status); err != nil {
				return model.Message{}, false, err
			}
		}
		return m, false, nil
	}
	seq, err := result.LastInsertId()
	if err != nil {
		return model.Message{}, false, err
	}
	if w.firstSeq == 0 {
		w.firstSeq = seq
	}
	if w.maxSeqLoaded && seq > w.maxSeq {
		w.maxSeq = seq
	}
	if it.hasMedia {
		w.recordInsertedMedia(seq, it.batchIdx, m.Media, totalMsgs)
	}
	it.state.recordInsert(m, history)
	return m, true, nil
}

func (w *writer) add(m model.Message, history bool, batchIdx int) (model.Message, bool, error) {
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
	totalMsgs := 0
	if batchIdx >= 0 {
		totalMsgs = batchIdx + 1
	}
	return w.insertPrepared(preparedMsg{
		m:        m,
		state:    state,
		status:   rank(m.Status),
		hasMedia: hasValidMedia(m),
		batchIdx: batchIdx,
	}, history, totalMsgs)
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
	ids := receipt.IDs
	if len(ids) == 0 {
		return nil
	}
	if len(ids) == 1 {
		res, err := w.tx.ExecContext(bgCtx, receiptUpdateSQL(1), status, jid, ids[0])
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n > 0 {
			w.scope.addMsgJID(jid)
		}
		return nil
	}
	var argsBuf [66]any
	for len(ids) > 0 {
		n := len(ids)
		if n > 64 {
			n = 64
		}
		bucket := 64
		for _, b := range receiptBuckets {
			if n <= b {
				bucket = b
				break
			}
		}
		args := argsBuf[:0]
		args = append(args, status, jid)
		for _, mid := range ids[:n] {
			args = append(args, mid)
		}
		last := ids[n-1]
		for k := n; k < bucket; k++ {
			args = append(args, last)
		}
		res, err := w.tx.ExecContext(bgCtx, receiptUpdateSQL(bucket), args...)
		if err != nil {
			return err
		}
		if changed, _ := res.RowsAffected(); changed > 0 {
			w.scope.addMsgJID(jid)
		}
		ids = ids[n:]
	}
	return nil
}

// MarkReadChanged clears the local unread counter for a visible, unlocked chat
// and reports whether the counter actually changed from >0 to 0.
func (s *Store) MarkReadChanged(ctx context.Context, chatID string) (bool, error) {
	if !validID(chatID) {
		return false, model.ErrInvalid
	}
	var changed bool
	err := s.write(ctx, func(tx *sql.Tx) (writeScope, func(), error) {
		jid, err := s.resolveTx(tx, chatID)
		if err != nil {
			return writeScope{}, nil, err
		}
		var locked, visible bool
		var unread int
		err = tx.QueryRowContext(bgCtx, "SELECT locked<>0,visible,unread FROM wc_chats WHERE jid=?", jid).Scan(&locked, &visible, &unread)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return writeScope{}, nil, model.ErrNotFound
		case err != nil:
			return writeScope{}, nil, err
		case locked:
			return writeScope{}, nil, model.ErrLocked
		case !visible:
			return writeScope{}, nil, model.ErrNotFound
		}
		if unread <= 0 {
			return writeScope{}, nil, nil
		}
		// A later message can legitimately have the same second as the last
		// read one. Keep the sequence watermark for revoke/expiry accounting.
		_, err = tx.ExecContext(bgCtx, `
			UPDATE wc_chats SET unread=0,read_ts=max(read_ts,last_ts),
				read_seq=(SELECT coalesce(max(seq),0) FROM wc_messages)
			WHERE jid=?
		`, jid)
		if err != nil {
			return writeScope{}, nil, err
		}
		changed = true
		return writeScope{
			chatsList: true,
			chatJIDs:  map[string]struct{}{jid: {}},
		}, nil, nil
	})
	if err != nil {
		return false, err
	}
	return changed, nil
}

func (s *Store) MarkRead(ctx context.Context, chatID string) error {
	_, err := s.MarkReadChanged(ctx, chatID)
	return err
}
