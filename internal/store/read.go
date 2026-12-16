package store

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const (
	DefaultLimit  = 50
	MaxLimit      = 200
	MaxQueryBytes = 256
	MaxQueryWords = 16
	MaxKeyBytes   = 256

	ftsDirectMax = 2048
)

var _ model.Reader = (*Store)(nil)

type queryer interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}
type scanner interface{ Scan(...any) error }

func validID(id string) bool {
	return id != "" && len(id) <= 512 && utf8.ValidString(id) && !strings.ContainsRune(id, 0)
}

func canonical(ctx context.Context, db queryer, id string) (string, error) {
	if !validID(id) {
		return "", model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var target string
	err := db.QueryRowContext(bgCtx, "SELECT target FROM wc_aliases WHERE source=?", id).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return target, err
}

// Power-of-2 IN (...) placeholder buckets keep SQLite's statement cache warm.
var (
	inBuckets       = [...]int{1, 4, 16, 64, 256, 512, 1024, 2048}
	inPlaceholdOnce sync.Once
	inPlaceholdMap  map[int]string
)

func inBucketSize(n int) int {
	for _, b := range inBuckets {
		if n <= b {
			return b
		}
	}
	return inBuckets[len(inBuckets)-1]
}

func inPlaceholders(bucket int) string {
	inPlaceholdOnce.Do(func() {
		m := make(map[int]string, len(inBuckets))
		for _, b := range inBuckets {
			if b == 1 {
				m[b] = "?"
			} else {
				m[b] = strings.Repeat("?,", b-1) + "?"
			}
		}
		inPlaceholdMap = m
	})
	return inPlaceholdMap[bucket]
}

// Cursors never contain a JID, text or search query. The unique row number
// breaks ties even when a whole history batch shares a WhatsApp timestamp.
func cursor(kind byte, ts, seq int64) string {
	var raw [17]byte
	raw[0] = kind
	binary.BigEndian.PutUint64(raw[1:], uint64(ts))
	binary.BigEndian.PutUint64(raw[9:], uint64(seq))
	return base64.RawURLEncoding.EncodeToString(raw[:])
}

func page(kind byte, token, query string, limit int) (int, int64, int64, error) {
	if limit < 0 || limit > MaxLimit || len(query) > MaxQueryBytes || !utf8.ValidString(query) || strings.ContainsRune(query, 0) {
		return 0, 0, 0, model.ErrInvalid
	}
	if limit == 0 {
		limit = DefaultLimit
	}
	if token == "" {
		return limit, 0, 0, nil
	}
	if len(token) != base64.RawURLEncoding.EncodedLen(17) {
		return 0, 0, 0, model.ErrInvalid
	}
	raw, err := base64.RawURLEncoding.Strict().DecodeString(token)
	if err != nil || len(raw) != 17 || raw[0] != kind {
		return 0, 0, 0, model.ErrInvalid
	}
	ts := int64(binary.BigEndian.Uint64(raw[1:]))
	seq := int64(binary.BigEndian.Uint64(raw[9:]))
	if ts < 0 || seq < 1 {
		return 0, 0, 0, model.ErrInvalid
	}
	return limit, ts, seq, nil
}

// Only pass generated terms to MATCH. FTS operators, wildcards, punctuation
// and quoted expressions from remote inputs can't change the query syntax.
func parseSearchWords(query string) ([]string, string, error) {
	words := strings.FieldsFunc(model.FoldSearch(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	if len(words) == 0 || len(words) > MaxQueryWords {
		return nil, "", model.ErrInvalid
	}
	return words, "body:" + strings.Join(words, "* body:") + "*", nil
}

const chatColumns = `
SELECT c.seq,c.jid,coalesce(nullif(c.name,''),c.jid),c.name_rank,c.is_group,c.unread,c.last_ts,c.timer,c.timer_version,
       c.locked<>0,c.visible,
       CASE WHEN c.preview_dirty=0 AND (c.preview_exp=0 OR c.preview_exp>unixepoch())
            THEN c.preview
            ELSE coalesce((SELECT CASE WHEN m.kind='deleted' THEN '[Mensaje eliminado]'
                                       WHEN m.body='' THEN '['||m.kind||']'
                                       ELSE substr(m.body,1,160) END
                           FROM wc_messages AS m
                           WHERE m.jid=c.jid AND (m.expires=0 OR m.expires>unixepoch())
                           ORDER BY m.ts DESC,m.seq DESC LIMIT 1),'')
       END
FROM wc_chats AS c`

func scanChat(row scanner) (model.Chat, int64, error) {
	var c model.Chat
	var seq int64
	var locked, visible bool
	err := row.Scan(&seq, &c.ID, &c.Name, &c.NamePriority, &c.Group, &c.Unread, &c.Timestamp,
		&c.Expiration, &c.TimerVersion, &locked, &visible, &c.Preview)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return model.Chat{}, 0, model.ErrNotFound
	case err != nil:
		return model.Chat{}, 0, err
	case locked:
		return model.Chat{}, 0, model.ErrLocked
	case !visible:
		return model.Chat{}, 0, model.ErrNotFound
	default:
		return c, seq, nil
	}
}

func (s *Store) loadMeta(ctx context.Context, metaGen, ext uint64) (*chatMeta, error) {
	if m, ok := s.cache.getMeta(metaGen, ext); ok {
		return m, nil
	}
	s.metaLoadMu.Lock()
	defer s.metaLoadMu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if m, ok := s.cache.getMeta(metaGen, ext); ok {
		return m, nil
	}
	m := &chatMeta{}
	rows, err := s.reader().QueryContext(bgCtx, "SELECT jid,name,locked<>0 FROM wc_chats WHERE locked<>0 OR (name_rank>=3 AND name<>'')")
	if err != nil {
		return nil, err
	}
	rowCount := 0
	for rows.Next() {
		if rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				rows.Close()
				return nil, err
			}
		}
		rowCount++
		var jid, name string
		var locked bool
		if err := rows.Scan(&jid, &name, &locked); err != nil {
			rows.Close()
			return nil, err
		}
		if locked {
			if m.locked == nil {
				m.locked = make(map[string]bool)
			}
			m.locked[jid] = true
		} else if name != "" {
			if m.savedNames == nil {
				m.savedNames = make(map[string]string)
			}
			m.savedNames[jid] = name
		}
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return nil, err
	}
	rows.Close()

	if err := ctx.Err(); err != nil {
		return nil, err
	}
	arows, err := s.reader().QueryContext(bgCtx, "SELECT source,target FROM wc_aliases")
	if err != nil {
		return nil, err
	}
	rowCount = 0
	for arows.Next() {
		if rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				arows.Close()
				return nil, err
			}
		}
		rowCount++
		var src, dst string
		if err := arows.Scan(&src, &dst); err != nil {
			arows.Close()
			return nil, err
		}
		if m.aliases == nil {
			m.aliases = make(map[string]string)
		}
		m.aliases[src] = dst
	}
	if err := arows.Err(); err != nil {
		arows.Close()
		return nil, err
	}
	arows.Close()

	s.cache.setMeta(metaGen, ext, m)
	return m, nil
}

func (s *Store) ensureExpiry(ctx context.Context, expGen, ext uint64) error {
	if _, ok := s.cache.getNextExpiry(expGen, ext); ok {
		return nil
	}
	when, err := s.queryNextExpiry(ctx)
	if err != nil {
		return err
	}
	s.cache.setNextExpiry(expGen, ext, when)
	return nil
}

func (s *Store) Chat(ctx context.Context, id string) (model.Chat, error) {
	if !validID(id) {
		return model.Chat{}, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return model.Chat{}, err
	}
	chatGen, metaGen, expGen, ext, usable := s.epoch.readChatToken()
	if usable {
		if c, err, ok := s.cache.getChat(chatGen, metaGen, expGen, ext, id); ok {
			return c, err
		}
		meta, err := s.loadMeta(ctx, metaGen, ext)
		if err != nil {
			return model.Chat{}, err
		}
		if err := s.ensureExpiry(ctx, expGen, ext); err != nil {
			return model.Chat{}, err
		}
		jid := meta.canonical(id)
		if meta.locked[jid] {
			s.cache.putChat(chatGen, metaGen, expGen, ext, jid, model.Chat{}, model.ErrLocked)
			return model.Chat{}, model.ErrLocked
		}
		c, _, err := scanChat(s.reader().QueryRowContext(bgCtx, chatColumns+" WHERE c.jid=?", jid))
		if err == nil || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrLocked) {
			s.cache.putChat(chatGen, metaGen, expGen, ext, jid, c, err)
		}
		return c, err
	}
	c, _, err := scanChat(s.reader().QueryRowContext(bgCtx, chatColumns+`
		WHERE c.jid=coalesce((SELECT target FROM wc_aliases WHERE source=?1),?1)`, id))
	return c, err
}

func (s *Store) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	limit, ts, seq, err := page('c', q.Cursor, q.Query, q.Limit)
	if err != nil {
		return model.Chats{}, err
	}
	if err := ctx.Err(); err != nil {
		return model.Chats{}, err
	}
	switch q.Filter {
	case "", "direct", "group", "unread":
	default:
		return model.Chats{}, model.ErrInvalid
	}
	key := model.ChatQuery{
		Query:  strings.TrimSpace(q.Query),
		Filter: q.Filter,
		Limit:  limit,
		Cursor: q.Cursor,
	}
	chatsGen, expGen, ext, usable := s.epoch.readChatsToken()
	if usable {
		if res, ok := s.cache.getChats(chatsGen, expGen, ext, key); ok {
			return res, nil
		}
		if err := s.ensureExpiry(ctx, expGen, ext); err != nil {
			return model.Chats{}, err
		}
	}
	res, err := s.chatsCold(ctx, key, limit, ts, seq)
	if err != nil {
		return model.Chats{}, err
	}
	if usable {
		s.cache.putChats(chatsGen, expGen, ext, key, res)
	}
	return res, nil
}

func (s *Store) chatsCold(ctx context.Context, q model.ChatQuery, limit int, ts, seq int64) (model.Chats, error) {
	stmt := chatColumns + " WHERE c.visible=1 AND c.locked=0"
	var args []any
	switch q.Filter {
	case "":
	case "direct":
		stmt += " AND c.is_group=0"
	case "group":
		stmt += " AND c.is_group=1"
	case "unread":
		stmt += " AND c.unread>0"
	default:
		return model.Chats{}, model.ErrInvalid
	}
	if q.Cursor != "" {
		stmt += " AND (c.last_ts,c.seq)<(?,?)"
		args = append(args, ts, seq)
	}
	if text := model.FoldSearch(q.Query); text != "" {
		stmt += " AND (instr(c.search_name,?) OR instr(c.jid,?))"
		args = append(args, text, text)
	}
	stmt += " ORDER BY c.last_ts DESC,c.seq DESC LIMIT ?"
	rows, err := s.reader().QueryContext(bgCtx, stmt, append(args, limit+1)...)
	if err != nil {
		return model.Chats{}, err
	}
	defer rows.Close()
	result := model.Chats{Items: make([]model.Chat, 0, limit)}
	rowCount := 0
	for rows.Next() {
		if rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				return model.Chats{}, err
			}
		}
		rowCount++
		if len(result.Items) == limit {
			result.Next = cursor('c', ts, seq)
			break
		}
		chat, n, err := scanChat(rows)
		if err != nil {
			return model.Chats{}, err
		}
		ts, seq = chat.Timestamp, n
		result.Items = append(result.Items, chat)
	}
	return result, rows.Err()
}

// ChatsByIDs returns unlocked, visible chats matching ids in newest-first order.
func (s *Store) ChatsByIDs(ctx context.Context, ids []string) ([]model.Chat, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return []model.Chat{}, nil
	}
	for _, id := range ids {
		if !validID(id) {
			return nil, model.ErrInvalid
		}
	}
	seen := make(map[string]struct{}, len(ids))
	jids := make([]string, 0, len(ids))
	metaGen, ext, usable := s.epoch.readMetaToken()
	if usable {
		meta, err := s.loadMeta(ctx, metaGen, ext)
		if err != nil {
			return nil, err
		}
		for _, id := range ids {
			jid := meta.canonical(id)
			if meta.locked[jid] {
				continue
			}
			if _, dup := seen[jid]; dup {
				continue
			}
			seen[jid] = struct{}{}
			jids = append(jids, jid)
		}
	} else {
		for _, id := range ids {
			jid, err := canonical(ctx, s.reader(), id)
			if err != nil {
				return nil, err
			}
			if _, dup := seen[jid]; dup {
				continue
			}
			seen[jid] = struct{}{}
			jids = append(jids, jid)
		}
	}
	if len(jids) == 0 {
		return []model.Chat{}, nil
	}
	type rankedChat struct {
		chat model.Chat
		seq  int64
	}
	var all []rankedChat
	multiChunk := len(jids) > 256
	items := make([]model.Chat, 0, len(jids))
	for len(jids) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := min(len(jids), 256)
		bucket := inBucketSize(n)
		args := make([]any, 0, bucket)
		for _, jid := range jids[:n] {
			args = append(args, jid)
		}
		last := jids[n-1]
		for k := n; k < bucket; k++ {
			args = append(args, last)
		}
		stmt := chatColumns + " WHERE c.visible=1 AND c.locked=0 AND c.jid IN (" + inPlaceholders(bucket) + ") ORDER BY c.last_ts DESC,c.seq DESC"
		rows, err := s.reader().QueryContext(bgCtx, stmt, args...)
		if err != nil {
			return nil, err
		}
		rowCount := 0
		for rows.Next() {
			if rowCount&63 == 0 {
				if err := ctx.Err(); err != nil {
					rows.Close()
					return nil, err
				}
			}
			rowCount++
			chat, seq, err := scanChat(rows)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if multiChunk {
				all = append(all, rankedChat{chat: chat, seq: seq})
			} else {
				items = append(items, chat)
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		jids = jids[n:]
	}
	if multiChunk {
		slices.SortFunc(all, func(a, b rankedChat) int {
			if c := cmp.Compare(b.chat.Timestamp, a.chat.Timestamp); c != 0 {
				return c
			}
			return cmp.Compare(b.seq, a.seq)
		})
		items = make([]model.Chat, len(all))
		for i, rc := range all {
			items[i] = rc.chat
		}
	}
	return items, nil
}

// Increasing rank makes late receipts monotonic, including an acknowledgement
// arriving before the local send call returns or after a timeout.
var statuses = [...]string{"", "pending", "unknown", "failed", "sent", "delivered", "read"}

func rank(status string) int {
	switch status {
	case "pending":
		return 1
	case "unknown":
		return 2
	case "failed":
		return 3
	case "sent":
		return 4
	case "delivered":
		return 5
	case "read":
		return 6
	default:
		return 0
	}
}

// Track media presence directly via the denormalized has_media column so text,
// search and IPC read paths never touch wc_media.
const messageFields = `
       m.mine,m.ts,m.kind,m.body,m.status,m.reply_to,m.edited_at>0,m.expires,
       CASE WHEN m.kind IN ('image','sticker') THEN m.has_media=0 ELSE 0 END
FROM wc_messages AS m`

const messageColumns = `
SELECT m.seq,m.jid,m.mid,m.sender_id,
       coalesce((SELECT name FROM wc_chats WHERE jid=m.sender_id AND locked=0 AND name_rank>=3 AND name<>''),m.sender),` + messageFields

const messageColumnsFast = `
SELECT m.seq,m.jid,m.mid,m.sender_id,m.sender,` + messageFields

const messageColumnsChat = `
SELECT m.seq,m.mid,m.sender_id,
       coalesce((SELECT name FROM wc_chats WHERE jid=m.sender_id AND locked=0 AND name_rank>=3 AND name<>''),m.sender),` + messageFields

const messageColumnsChatFast = `
SELECT m.seq,m.mid,m.sender_id,m.sender,` + messageFields

func selectMessageCols(useFastCols, singleChat bool) string {
	if singleChat {
		if useFastCols {
			return messageColumnsChatFast
		}
		return messageColumnsChat
	}
	if useFastCols {
		return messageColumnsFast
	}
	return messageColumns
}

func scanMessage(row scanner) (model.Message, int64, error) {
	var m model.Message
	var seq int64
	var status int
	err := row.Scan(&seq, &m.ChatID, &m.ID, &m.SenderID, &m.Sender, &m.FromMe, &m.Timestamp, &m.Kind,
		&m.Text, &status, &m.ReplyTo, &m.Edited, &m.ExpiresAt, &m.MediaMissing)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Message{}, 0, model.ErrNotFound
	}
	if status >= 0 && status < len(statuses) {
		m.Status = statuses[status]
	}
	return m, seq, err
}

func scanMessageForChat(row scanner, jid string) (model.Message, int64, error) {
	var m model.Message
	m.ChatID = jid
	var seq int64
	var status int
	err := row.Scan(&seq, &m.ID, &m.SenderID, &m.Sender, &m.FromMe, &m.Timestamp, &m.Kind,
		&m.Text, &status, &m.ReplyTo, &m.Edited, &m.ExpiresAt, &m.MediaMissing)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Message{}, 0, model.ErrNotFound
	}
	if status >= 0 && status < len(statuses) {
		m.Status = statuses[status]
	}
	return m, seq, err
}

func applySavedName(m *model.Message, saved map[string]string) {
	if len(saved) > 0 && m.SenderID != "" {
		if name, ok := saved[m.SenderID]; ok {
			m.Sender = name
		}
	}
}

func lookupMessage(ctx context.Context, db queryer, jid, mid string) (model.Message, error) {
	if err := ctx.Err(); err != nil {
		return model.Message{}, err
	}
	m, _, err := scanMessageForChat(db.QueryRowContext(bgCtx, messageColumnsChat+`
		WHERE m.jid=? AND m.mid=? AND (m.expires=0 OR m.expires>unixepoch())`, jid, mid), jid)
	return m, err
}

func (s *Store) unlockedChat(ctx context.Context, chatID string) (string, error) {
	if !validID(chatID) {
		return "", model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return "", err
	}
	var jid string
	var locked bool
	err := s.reader().QueryRowContext(bgCtx, `
		SELECT jid,locked<>0 FROM wc_chats WHERE jid=coalesce((SELECT target FROM wc_aliases WHERE source=?1),?1)
	`, chatID).Scan(&jid, &locked)
	if errors.Is(err, sql.ErrNoRows) {
		return "", model.ErrNotFound
	}
	if locked {
		return "", model.ErrLocked
	}
	return jid, err
}

func (s *Store) Message(ctx context.Context, chatID, id string) (model.Message, error) {
	if !validID(id) || !validID(chatID) {
		return model.Message{}, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return model.Message{}, err
	}
	metaGen, ext, usable := s.epoch.readMetaToken()
	if usable {
		meta, err := s.loadMeta(ctx, metaGen, ext)
		if err != nil {
			return model.Message{}, err
		}
		jid := meta.canonical(chatID)
		if meta.locked[jid] {
			return model.Message{}, model.ErrLocked
		}
		m, _, err := scanMessageForChat(s.reader().QueryRowContext(bgCtx, messageColumnsChatFast+`
			WHERE m.jid=? AND m.mid=? AND (m.expires=0 OR m.expires>unixepoch())`, jid, id), jid)
		if err != nil {
			return model.Message{}, err
		}
		applySavedName(&m, meta.savedNames)
		return m, nil
	}
	jid, err := s.unlockedChat(ctx, chatID)
	if err != nil {
		return model.Message{}, err
	}
	return lookupMessage(ctx, s.reader(), jid, id)
}

// MessagesByID loads non-expired messages matching ids in chatID in one query,
// resolving aliases, enforcing chat locks and applying saved contact names.
func (s *Store) MessagesByID(ctx context.Context, chatID string, ids []string) ([]model.Message, error) {
	if !validID(chatID) {
		return nil, model.ErrInvalid
	}
	for _, id := range ids {
		if !validID(id) {
			return nil, model.ErrInvalid
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var jid string
	var saved map[string]string
	useFastCols := false
	metaGen, ext, usable := s.epoch.readMetaToken()
	if usable {
		meta, err := s.loadMeta(ctx, metaGen, ext)
		if err != nil {
			return nil, err
		}
		jid = meta.canonical(chatID)
		if meta.locked[jid] {
			return nil, model.ErrLocked
		}
		useFastCols = true
		saved = meta.savedNames
	} else {
		var err error
		jid, err = s.unlockedChat(ctx, chatID)
		if errors.Is(err, model.ErrNotFound) {
			return []model.Message{}, nil
		}
		if err != nil {
			return nil, err
		}
	}
	if len(ids) == 0 {
		return []model.Message{}, nil
	}
	if len(ids) > 256 {
		seen := make(map[string]struct{}, len(ids))
		dedup := make([]string, 0, len(ids))
		for _, id := range ids {
			if _, ok := seen[id]; ok {
				continue
			}
			seen[id] = struct{}{}
			dedup = append(dedup, id)
		}
		ids = dedup
	}
	cols := selectMessageCols(useFastCols, true)
	result := make([]model.Message, 0, len(ids))
	for len(ids) > 0 {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		n := min(len(ids), 256)
		bucket := inBucketSize(n)
		args := make([]any, 0, bucket+1)
		args = append(args, jid)
		for _, id := range ids[:n] {
			args = append(args, id)
		}
		last := ids[n-1]
		for k := n; k < bucket; k++ {
			args = append(args, last)
		}
		stmt := cols + " WHERE m.jid=? AND m.mid IN (" + inPlaceholders(bucket) + ") AND (m.expires=0 OR m.expires>unixepoch())"
		rows, err := s.reader().QueryContext(bgCtx, stmt, args...)
		if err != nil {
			return nil, err
		}
		rowCount := 0
		for rows.Next() {
			if rowCount&63 == 0 {
				if err := ctx.Err(); err != nil {
					rows.Close()
					return nil, err
				}
			}
			rowCount++
			m, _, err := scanMessageForChat(rows, jid)
			if err != nil {
				rows.Close()
				return nil, err
			}
			if useFastCols {
				applySavedName(&m, saved)
			}
			result = append(result, m)
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		ids = ids[n:]
	}
	return result, nil
}

func (s *Store) Messages(ctx context.Context, q model.MessageQuery) (model.Messages, error) {
	limit, ts, seq, err := page('m', q.Cursor, q.Query, q.Limit)
	if err != nil {
		return model.Messages{}, err
	}
	if q.Query == "" && q.ChatID == "" {
		return model.Messages{}, model.ErrInvalid
	}
	trimmed := strings.TrimSpace(q.Query)
	if q.Query != "" && trimmed == "" {
		return model.Messages{}, model.ErrInvalid
	}
	if q.ChatID != "" && !validID(q.ChatID) {
		return model.Messages{}, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return model.Messages{}, err
	}
	key := model.MessageQuery{
		ChatID: q.ChatID,
		Query:  trimmed,
		Limit:  limit,
		Cursor: q.Cursor,
	}
	msgGen, metaGen, expGen, ext, usable := s.epoch.readMessagesToken()
	if usable {
		if res, ok := s.cache.getMessages(msgGen, metaGen, expGen, ext, key); ok {
			return res, nil
		}
	}
	var words []string
	var match string
	if trimmed != "" {
		words, match, err = parseSearchWords(trimmed)
		if err != nil {
			return model.Messages{}, err
		}
	}
	var meta *chatMeta
	var jid string
	if usable {
		meta, err = s.loadMeta(ctx, metaGen, ext)
		if err != nil {
			return model.Messages{}, err
		}
		if err := s.ensureExpiry(ctx, expGen, ext); err != nil {
			return model.Messages{}, err
		}
		if q.ChatID != "" {
			jid = meta.canonical(q.ChatID)
			if meta.locked[jid] {
				return model.Messages{}, model.ErrLocked
			}
			key.ChatID = jid
		}
	} else if q.ChatID != "" {
		jid, err = s.unlockedChat(ctx, q.ChatID)
		if errors.Is(err, model.ErrNotFound) {
			return model.Messages{Items: []model.Message{}}, nil
		}
		if err != nil {
			return model.Messages{}, err
		}
	}

	var saved map[string]string
	useFastCols := meta != nil
	if meta != nil {
		saved = meta.savedNames
	}

	res, err := s.messagesCold(ctx, q.Cursor != "", limit, ts, seq, jid, words, match, useFastCols, saved)
	if err != nil {
		return model.Messages{}, err
	}
	if usable {
		s.cache.putMessages(msgGen, metaGen, expGen, ext, key, res)
	}
	return res, nil
}

func (s *Store) messagesCold(
	ctx context.Context, hasCursor bool, limit int, ts, seq int64,
	jid string, words []string, match string, useFastCols bool, saved map[string]string,
) (model.Messages, error) {
	singleChat := jid != ""
	cols := selectMessageCols(useFastCols, singleChat)
	// Fast non-search chat timeline read.
	if match == "" {
		stmt := cols + " WHERE (m.expires=0 OR m.expires>unixepoch()) AND m.jid=?"
		var argsBuf [4]any
		args := argsBuf[:0]
		args = append(args, jid)
		if hasCursor {
			stmt += " AND (m.ts,m.seq)<(?,?)"
			args = append(args, ts, seq)
		}
		stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
		args = append(args, limit+1)
		rows, err := s.reader().QueryContext(bgCtx, stmt, args...)
		if err != nil {
			return model.Messages{}, err
		}
		defer rows.Close()
		result := model.Messages{Items: make([]model.Message, 0, limit)}
		rowCount := 0
		for rows.Next() {
			if rowCount&63 == 0 {
				if err := ctx.Err(); err != nil {
					return model.Messages{}, err
				}
			}
			rowCount++
			if len(result.Items) == limit {
				result.Next = cursor('m', ts, seq)
				break
			}
			m, n, err := scanMessageForChat(rows, jid)
			if err != nil {
				return model.Messages{}, err
			}
			if useFastCols {
				applySavedName(&m, saved)
			}
			result.Items = append(result.Items, m)
			ts, seq = m.Timestamp, n
		}
		if err := rows.Err(); err != nil {
			return model.Messages{}, err
		}
		slices.Reverse(result.Items)
		return result, nil
	}

	// Keep the probes and their results on one read snapshot. A concurrent
	// edit can change the matched body, and Clear reuses sequence numbers
	// for a different account. Only uncached searches span multiple reads.
	tx, err := s.reader().BeginTx(ctx, nil)
	if err != nil {
		return model.Messages{}, err
	}
	defer tx.Rollback()

	// Adaptive search: for ASCII-folded terms, scan a bounded newest-first 3-column
	// window before invoking FTS4, then hydrate only matching seqs.
	if allASCIIAlnum(words) {
		res, done, curTS, curSeq, matchTS, matchSeq, err := searchWindowScan(ctx, tx, cols, useFastCols, saved, hasCursor, limit, ts, seq, jid, words)
		if err != nil {
			return model.Messages{}, err
		}
		if done {
			slices.Reverse(res.Items)
			return res, nil
		}
		if curSeq > 0 {
			// Continue with FTS4 strictly older than the scanned window.
			if err := appendMessagesFTS(ctx, tx, cols, useFastCols, saved, &res, limit, true, curTS, curSeq, matchTS, matchSeq, jid, match); err != nil {
				return model.Messages{}, err
			}
			slices.Reverse(res.Items)
			return res, nil
		}
	}

	res := model.Messages{Items: make([]model.Message, 0, limit)}
	if err := appendMessagesFTS(ctx, tx, cols, useFastCols, saved, &res, limit, hasCursor, ts, seq, ts, seq, jid, match); err != nil {
		return model.Messages{}, err
	}
	slices.Reverse(res.Items)
	return res, nil
}

// searchWindowScan scans newest-first 3-column chunks (seq, ts, body) and
// filters in Go using exact unicode61 Latin-1 prefix rules, hydrating only
// matching seqs via a single bucketed IN (...) query.
func searchWindowScan(
	ctx context.Context, tx *sql.Tx, cols string, useFastCols bool, saved map[string]string,
	hasCursor bool, limit int, ts, seq int64, jid string, words []string,
) (res model.Messages, done bool, lastTS, lastSeq, matchTS, matchSeq int64, err error) {
	curHas := hasCursor
	curTS, curSeq := ts, seq
	totalScanned := 0
	win := max(limit+1, 64)
	if jid == "" {
		// Small initial probe keeps rare global searches fast while still
		// detecting frequent terms immediately.
		win = min(win, 20)
	}
	var matchedSeqs []int64
	hasMore := false

	for {
		if err := ctx.Err(); err != nil {
			return model.Messages{}, false, 0, 0, 0, 0, err
		}
		stmt := "SELECT m.seq,m.ts,m.body FROM wc_messages AS m"
		if jid == "" {
			stmt += " INDEXED BY wc_messages_clock"
		}
		stmt += " WHERE (m.expires=0 OR m.expires>unixepoch())"
		var argsBuf [4]any
		args := argsBuf[:0]
		if jid != "" {
			stmt += " AND m.jid=?"
			args = append(args, jid)
		}
		if curHas {
			stmt += " AND (m.ts,m.seq)<(?,?)"
			args = append(args, curTS, curSeq)
		}
		stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
		args = append(args, win)
		rows, qerr := tx.QueryContext(bgCtx, stmt, args...)
		if qerr != nil {
			return model.Messages{}, false, 0, 0, 0, 0, qerr
		}
		scanned := 0
		for rows.Next() {
			if scanned&63 == 0 {
				if cerr := ctx.Err(); cerr != nil {
					rows.Close()
					return model.Messages{}, false, 0, 0, 0, 0, cerr
				}
			}
			var n, mTS int64
			var body string
			if serr := rows.Scan(&n, &mTS, &body); serr != nil {
				rows.Close()
				return model.Messages{}, false, 0, 0, 0, 0, serr
			}
			scanned++
			curHas, curTS, curSeq = true, mTS, n
			matched, ok := matchesASCIIWords(body, words)
			if !ok {
				rows.Close()
				return model.Messages{}, false, 0, 0, 0, 0, nil
			}
			if !matched {
				continue
			}
			if len(matchedSeqs) == limit {
				hasMore = true
				done = true
				break
			}
			if matchedSeqs == nil {
				matchedSeqs = make([]int64, 0, min(limit, 64))
			}
			matchedSeqs = append(matchedSeqs, n)
			matchTS, matchSeq = mTS, n
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return model.Messages{}, false, 0, 0, 0, 0, rerr
		}
		rows.Close()
		if done {
			break
		}
		totalScanned += scanned
		if scanned < win {
			done = true
			break
		}
		// Keep scanning if the hit rate indicates a common term; otherwise hand off to FTS4.
		if len(matchedSeqs)*8 >= totalScanned && totalScanned < 2048 {
			win = 256
			continue
		}
		break
	}

	res = model.Messages{Items: make([]model.Message, 0, limit)}
	if len(matchedSeqs) == 0 {
		return res, done, curTS, curSeq, matchTS, matchSeq, nil
	}
	if err := hydrateMatchedSeqs(ctx, tx, cols, useFastCols, saved, jid, matchedSeqs, &res, &matchTS, &matchSeq); err != nil {
		return model.Messages{}, false, 0, 0, 0, 0, err
	}
	if hasMore && len(res.Items) > 0 {
		res.Next = cursor('m', matchTS, matchSeq)
	}
	return res, done, curTS, curSeq, matchTS, matchSeq, nil
}

func hydrateMatchedSeqs(
	ctx context.Context, tx *sql.Tx, cols string, useFastCols bool, saved map[string]string,
	jid string, seqs []int64, res *model.Messages, matchTS, matchSeq *int64,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	bucket := inBucketSize(len(seqs))
	args := make([]any, 0, bucket)
	for _, id := range seqs {
		args = append(args, id)
	}
	last := seqs[len(seqs)-1]
	for k := len(seqs); k < bucket; k++ {
		args = append(args, last)
	}
	stmt := cols + " WHERE m.seq IN (" + inPlaceholders(bucket) + ") AND (m.expires=0 OR m.expires>unixepoch()) ORDER BY m.ts DESC,m.seq DESC"
	rows, err := tx.QueryContext(bgCtx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	rowCount := 0
	for rows.Next() {
		if rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rowCount++
		var m model.Message
		var n int64
		if jid != "" {
			m, n, err = scanMessageForChat(rows, jid)
		} else {
			m, n, err = scanMessage(rows)
		}
		if err != nil {
			return err
		}
		if useFastCols {
			applySavedName(&m, saved)
		}
		res.Items = append(res.Items, m)
		*matchTS, *matchSeq = m.Timestamp, n
	}
	return rows.Err()
}

func appendMessagesFTS(
	ctx context.Context, tx *sql.Tx, cols string, useFastCols bool, saved map[string]string,
	res *model.Messages, limit int, hasCursor bool, ts, seq, matchTS, matchSeq int64, jid, match string,
) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	ftsMatch := match
	if jid != "" {
		// Intersect the posting lists before collecting matching row IDs.
		// The separate equality check below remains authoritative.
		ftsMatch = "chat_key:" + hex.EncodeToString([]byte(jid)) + " " + match
	}
	// Single-pass bounded probe: if <= ftsDirectMax docids match, fetch them
	// directly by INTEGER PRIMARY KEY via power-of-2 bucketed IN (...) without
	// running FTS4 MATCH a second time.
	probeRows, err := tx.QueryContext(bgCtx, "SELECT docid FROM wc_search WHERE wc_search MATCH ? LIMIT 2049", ftsMatch)
	if err != nil {
		return err
	}
	docids := make([]int64, 0, 64)
	rowCount := 0
	for probeRows.Next() {
		if rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				probeRows.Close()
				return err
			}
		}
		rowCount++
		var id int64
		if err := probeRows.Scan(&id); err != nil {
			probeRows.Close()
			return err
		}
		docids = append(docids, id)
	}
	if err := probeRows.Err(); err != nil {
		probeRows.Close()
		return err
	}
	probeRows.Close()
	if len(docids) == 0 {
		return nil
	}

	remaining := limit - len(res.Items)
	var stmt string
	var args []any
	queryCtx := bgCtx
	if len(docids) <= ftsDirectMax {
		bucket := inBucketSize(len(docids))
		stmt = cols + " WHERE m.seq IN (" + inPlaceholders(bucket) + ") AND (m.expires=0 OR m.expires>unixepoch())"
		args = make([]any, 0, bucket+4)
		for _, id := range docids {
			args = append(args, id)
		}
		last := docids[len(docids)-1]
		for k := len(docids); k < bucket; k++ {
			args = append(args, last)
		}
		if jid != "" {
			stmt += " AND m.jid=?"
			args = append(args, jid)
		}
		if hasCursor {
			stmt += " AND (m.ts,m.seq)<(?,?)"
			args = append(args, ts, seq)
		}
		stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
		args = append(args, remaining+1)
	} else {
		// Unbounded fallback full-scan: preserve caller ctx so long queries
		// can still be interrupted via sqlite3_interrupt.
		queryCtx = ctx
		stmt = cols
		if jid == "" {
			stmt += " INDEXED BY wc_messages_clock"
		}
		stmt += " WHERE (m.expires=0 OR m.expires>unixepoch()) AND m.seq IN (SELECT docid FROM wc_search WHERE wc_search MATCH ?)"
		args = make([]any, 0, 5)
		args = append(args, ftsMatch)
		if jid != "" {
			stmt += " AND m.jid=?"
			args = append(args, jid)
		}
		if hasCursor {
			stmt += " AND (m.ts,m.seq)<(?,?)"
			args = append(args, ts, seq)
		}
		stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
		args = append(args, remaining+1)
	}

	rows, err := tx.QueryContext(queryCtx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	rowCount = 0
	for rows.Next() {
		if queryCtx == bgCtx && rowCount&63 == 0 {
			if err := ctx.Err(); err != nil {
				return err
			}
		}
		rowCount++
		if len(res.Items) == limit {
			res.Next = cursor('m', matchTS, matchSeq)
			break
		}
		var m model.Message
		var n int64
		if jid != "" {
			m, n, err = scanMessageForChat(rows, jid)
		} else {
			m, n, err = scanMessage(rows)
		}
		if err != nil {
			return err
		}
		if useFastCols {
			applySavedName(&m, saved)
		}
		res.Items = append(res.Items, m)
		matchTS, matchSeq = m.Timestamp, n
	}
	return rows.Err()
}

func (s *Store) queryNextExpiry(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	var when int64
	err := s.reader().QueryRowContext(bgCtx, `
		SELECT coalesce(min(next),0) FROM (
			SELECT min(expires) AS next FROM wc_messages WHERE expires>0
			UNION ALL SELECT min(gc) FROM wc_overrides WHERE gc>0
		)`).Scan(&when)
	return when, err
}

// NextExpiry lets the service sleep until a deletion is due. Both MIN lookups
// use the partial expiry indexes, including when most messages never expire.
func (s *Store) NextExpiry(ctx context.Context) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	expGen, ext, usable := s.epoch.readExpiryToken()
	if usable {
		if when, ok := s.cache.getNextExpiry(expGen, ext); ok {
			return when, nil
		}
		when, err := s.queryNextExpiry(ctx)
		if err != nil {
			return 0, err
		}
		s.cache.setNextExpiry(expGen, ext, when)
		return when, nil
	}
	return s.queryNextExpiry(ctx)
}
