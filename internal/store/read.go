package store

import (
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"slices"
	"strings"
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
	var target string
	err := db.QueryRowContext(ctx, "SELECT target FROM wc_aliases WHERE source=?", id).Scan(&target)
	if errors.Is(err, sql.ErrNoRows) {
		return id, nil
	}
	return target, err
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

func (s *Store) loadMeta(ctx context.Context, gen, ext uint64) (*chatMeta, error) {
	if m, ok := s.cache.getMeta(gen, ext); ok {
		return m, nil
	}
	m := &chatMeta{}
	rows, err := s.db.QueryContext(ctx, "SELECT jid,name,locked<>0 FROM wc_chats WHERE locked<>0 OR (name_rank>=3 AND name<>'')")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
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

	arows, err := s.db.QueryContext(ctx, "SELECT source,target FROM wc_aliases")
	if err != nil {
		return nil, err
	}
	for arows.Next() {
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

	when, err := s.queryNextExpiry(ctx)
	if err != nil {
		return nil, err
	}
	m.hasExpiry = true
	m.nextExpiry = when
	s.cache.setMeta(gen, ext, m)
	return m, nil
}

func (s *Store) Chat(ctx context.Context, id string) (model.Chat, error) {
	if !validID(id) {
		return model.Chat{}, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return model.Chat{}, err
	}
	gen, ext, usable := s.epoch.readToken()
	if usable {
		if c, err, ok := s.cache.getChat(gen, ext, id); ok {
			return c, err
		}
		if _, err := s.loadMeta(ctx, gen, ext); err != nil {
			return model.Chat{}, err
		}
	}
	c, _, err := scanChat(s.db.QueryRowContext(ctx, chatColumns+`
		WHERE c.jid=coalesce((SELECT target FROM wc_aliases WHERE source=?1),?1)`, id))
	if usable && (err == nil || errors.Is(err, model.ErrNotFound) || errors.Is(err, model.ErrLocked)) {
		s.cache.putChat(gen, ext, id, c, err)
	}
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
	gen, ext, usable := s.epoch.readToken()
	if usable {
		if res, ok := s.cache.getChats(gen, ext, q); ok {
			return res, nil
		}
		if _, err := s.loadMeta(ctx, gen, ext); err != nil {
			return model.Chats{}, err
		}
	}
	res, err := s.chatsCold(ctx, q, limit, ts, seq)
	if err != nil {
		return model.Chats{}, err
	}
	if usable {
		s.cache.putChats(gen, ext, q, res)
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
	if text := model.FoldSearch(strings.TrimSpace(q.Query)); text != "" {
		stmt += " AND (instr(c.search_name,?) OR instr(c.jid,?))"
		args = append(args, text, text)
	}
	stmt += " ORDER BY c.last_ts DESC,c.seq DESC LIMIT ?"
	rows, err := s.db.QueryContext(ctx, stmt, append(args, limit+1)...)
	if err != nil {
		return model.Chats{}, err
	}
	defer rows.Close()
	result := model.Chats{Items: make([]model.Chat, 0, limit)}
	for rows.Next() {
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

// Only check for the media row by primary key. Bytes and download credentials
// are read separately, when the local terminal actually shows the image.
const messageFields = `
       m.mine,m.ts,m.kind,m.body,m.status,m.reply_to,m.edited_at>0,m.expires,
       CASE WHEN m.kind IN ('image','sticker') THEN
           NOT EXISTS (SELECT 1 FROM wc_media a WHERE a.seq=m.seq)
       ELSE 0 END
FROM wc_messages AS m`

const messageColumns = `
SELECT m.seq,m.jid,m.mid,m.sender_id,
       coalesce((SELECT name FROM wc_chats WHERE jid=m.sender_id AND locked=0 AND name_rank>=3 AND name<>''),m.sender),` + messageFields

const messageColumnsFast = `
SELECT m.seq,m.jid,m.mid,m.sender_id,m.sender,` + messageFields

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

func applySavedName(m *model.Message, saved map[string]string) {
	if len(saved) > 0 && m.SenderID != "" {
		if name, ok := saved[m.SenderID]; ok {
			m.Sender = name
		}
	}
}

func lookupMessage(ctx context.Context, db queryer, jid, mid string) (model.Message, error) {
	m, _, err := scanMessage(db.QueryRowContext(ctx, messageColumns+`
		WHERE m.jid=? AND m.mid=? AND (m.expires=0 OR m.expires>unixepoch())`, jid, mid))
	return m, err
}

func (s *Store) unlockedChat(ctx context.Context, chatID string) (string, error) {
	if !validID(chatID) {
		return "", model.ErrInvalid
	}
	var jid string
	var locked bool
	err := s.db.QueryRowContext(ctx, `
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
	gen, ext, usable := s.epoch.readToken()
	if usable {
		meta, err := s.loadMeta(ctx, gen, ext)
		if err != nil {
			return model.Message{}, err
		}
		jid := chatID
		if target, ok := meta.aliases[chatID]; ok {
			jid = target
		}
		if meta.locked[jid] {
			return model.Message{}, model.ErrLocked
		}
		m, _, err := scanMessage(s.db.QueryRowContext(ctx, messageColumnsFast+`
			WHERE m.jid=? AND m.mid=? AND (m.expires=0 OR m.expires>unixepoch())`, jid, id))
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
	return lookupMessage(ctx, s.db, jid, id)
}

func (s *Store) Messages(ctx context.Context, q model.MessageQuery) (model.Messages, error) {
	limit, ts, seq, err := page('m', q.Cursor, q.Query, q.Limit)
	if err != nil {
		return model.Messages{}, err
	}
	if q.Query == "" && q.ChatID == "" {
		return model.Messages{}, model.ErrInvalid
	}
	if q.ChatID != "" && !validID(q.ChatID) {
		return model.Messages{}, model.ErrInvalid
	}
	if err := ctx.Err(); err != nil {
		return model.Messages{}, err
	}
	gen, ext, usable := s.epoch.readToken()
	if usable {
		if res, ok := s.cache.getMessages(gen, ext, q); ok {
			return res, nil
		}
	}
	var words []string
	var match string
	if q.Query != "" {
		words, match, err = parseSearchWords(q.Query)
		if err != nil {
			return model.Messages{}, err
		}
	}
	var meta *chatMeta
	var jid string
	if usable {
		meta, err = s.loadMeta(ctx, gen, ext)
		if err != nil {
			return model.Messages{}, err
		}
		if q.ChatID != "" {
			jid = q.ChatID
			if target, ok := meta.aliases[q.ChatID]; ok {
				jid = target
			}
			if meta.locked[jid] {
				return model.Messages{}, model.ErrLocked
			}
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
		s.cache.putMessages(gen, ext, q, res)
	}
	return res, nil
}

func (s *Store) messagesCold(
	ctx context.Context, hasCursor bool, limit int, ts, seq int64,
	jid string, words []string, match string, useFastCols bool, saved map[string]string,
) (model.Messages, error) {
	cols := messageColumns
	if useFastCols {
		cols = messageColumnsFast
	}
	// Fast non-search chat timeline read.
	if match == "" {
		stmt := cols + " WHERE (m.expires=0 OR m.expires>unixepoch()) AND m.jid=?"
		args := make([]any, 0, 4)
		args = append(args, jid)
		if hasCursor {
			stmt += " AND (m.ts,m.seq)<(?,?)"
			args = append(args, ts, seq)
		}
		stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
		args = append(args, limit+1)
		rows, err := s.db.QueryContext(ctx, stmt, args...)
		if err != nil {
			return model.Messages{}, err
		}
		defer rows.Close()
		result := model.Messages{Items: make([]model.Message, 0, limit)}
		for rows.Next() {
			if len(result.Items) == limit {
				result.Next = cursor('m', ts, seq)
				break
			}
			m, n, err := scanMessage(rows)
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

	// Adaptive search: for ASCII-folded terms, scan a bounded newest-first window
	// before invoking FTS4. Frequent terms and in-chat searches complete in ~80µs
	// without decompressing 50k-row posting lists; rare terms switch to single-pass
	// FTS4 after the first small window.
	if allASCIIAlnum(words) {
		res, done, curTS, curSeq, matchTS, matchSeq, err := s.searchWindowScan(ctx, cols, useFastCols, saved, hasCursor, limit, ts, seq, jid, words)
		if err != nil {
			return model.Messages{}, err
		}
		if done {
			slices.Reverse(res.Items)
			return res, nil
		}
		if curSeq > 0 {
			// Continue with FTS4 strictly older than the scanned window.
			if err := s.appendMessagesFTS(ctx, cols, useFastCols, saved, &res, limit, true, curTS, curSeq, matchTS, matchSeq, jid, match); err != nil {
				return model.Messages{}, err
			}
			slices.Reverse(res.Items)
			return res, nil
		}
	}

	res := model.Messages{Items: make([]model.Message, 0, limit)}
	if err := s.appendMessagesFTS(ctx, cols, useFastCols, saved, &res, limit, hasCursor, ts, seq, ts, seq, jid, match); err != nil {
		return model.Messages{}, err
	}
	slices.Reverse(res.Items)
	return res, nil
}

// searchWindowScan scans newest-first chunks and filters in Go using exact
// unicode61 Latin-1 prefix rules. Returns done=true when the page is full or
// the chat/DB is exhausted. Returns curSeq=0, done=false to restart from the
// original cursor via FTS4 if an exotic non-Latin-1 script is encountered.
func (s *Store) searchWindowScan(
	ctx context.Context, cols string, useFastCols bool, saved map[string]string,
	hasCursor bool, limit int, ts, seq int64, jid string, words []string,
) (res model.Messages, done bool, lastTS, lastSeq, matchTS, matchSeq int64, err error) {
	res = model.Messages{Items: make([]model.Message, 0, limit)}
	curHas := hasCursor
	curTS, curSeq := ts, seq
	totalScanned := 0
	win := max(limit+1, 64)
	if jid == "" {
		// Small initial probe keeps rare global searches fast while still
		// detecting frequent terms immediately.
		win = min(win, 20)
	}

	for {
		stmt := cols
		if jid == "" {
			stmt += " INDEXED BY wc_messages_clock"
		}
		stmt += " WHERE (m.expires=0 OR m.expires>unixepoch())"
		args := make([]any, 0, 4)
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
		rows, qerr := s.db.QueryContext(ctx, stmt, args...)
		if qerr != nil {
			return model.Messages{}, false, 0, 0, 0, 0, qerr
		}
		scanned := 0
		for rows.Next() {
			m, n, serr := scanMessage(rows)
			if serr != nil {
				rows.Close()
				return model.Messages{}, false, 0, 0, 0, 0, serr
			}
			scanned++
			curHas, curTS, curSeq = true, m.Timestamp, n
			matched, ok := matchesASCIIWords(m.Text, words)
			if !ok {
				rows.Close()
				return model.Messages{}, false, 0, 0, 0, 0, nil
			}
			if !matched {
				continue
			}
			if len(res.Items) == limit {
				res.Next = cursor('m', matchTS, matchSeq)
				rows.Close()
				return res, true, curTS, curSeq, matchTS, matchSeq, nil
			}
			if useFastCols {
				applySavedName(&m, saved)
			}
			res.Items = append(res.Items, m)
			matchTS, matchSeq = m.Timestamp, n
		}
		if rerr := rows.Err(); rerr != nil {
			rows.Close()
			return model.Messages{}, false, 0, 0, 0, 0, rerr
		}
		rows.Close()
		totalScanned += scanned
		if scanned < win {
			return res, true, curTS, curSeq, matchTS, matchSeq, nil
		}
		// Keep scanning if the hit rate indicates a common term; otherwise hand off to FTS4.
		if len(res.Items)*8 >= totalScanned && totalScanned < 2048 {
			win = 256
			continue
		}
		return res, false, curTS, curSeq, matchTS, matchSeq, nil
	}
}

func (s *Store) appendMessagesFTS(
	ctx context.Context, cols string, useFastCols bool, saved map[string]string,
	res *model.Messages, limit int, hasCursor bool, ts, seq, matchTS, matchSeq int64, jid, match string,
) error {
	ftsMatch := match
	if jid != "" {
		// Intersect the posting lists before collecting matching row IDs.
		// The separate equality check below remains authoritative.
		ftsMatch = "chat_key:" + hex.EncodeToString([]byte(jid)) + " " + match
	}
	// Single-pass bounded probe: if <= 512 docids match, fetch them directly by
	// INTEGER PRIMARY KEY without running FTS4 MATCH a second time.
	probeRows, err := s.db.QueryContext(ctx, "SELECT docid FROM wc_search WHERE wc_search MATCH ? LIMIT 513", ftsMatch)
	if err != nil {
		return err
	}
	docids := make([]int64, 0, 64)
	for probeRows.Next() {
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
	if len(docids) <= 512 {
		var sb strings.Builder
		sb.Grow(len(cols) + len(docids)*2 + 128)
		sb.WriteString(cols)
		sb.WriteString(" WHERE m.seq IN (")
		for i := range docids {
			if i > 0 {
				sb.WriteByte(',')
			}
			sb.WriteByte('?')
		}
		sb.WriteString(") AND (m.expires=0 OR m.expires>unixepoch())")
		args = make([]any, 0, len(docids)+4)
		for _, id := range docids {
			args = append(args, id)
		}
		if jid != "" {
			sb.WriteString(" AND m.jid=?")
			args = append(args, jid)
		}
		if hasCursor {
			sb.WriteString(" AND (m.ts,m.seq)<(?,?)")
			args = append(args, ts, seq)
		}
		sb.WriteString(" ORDER BY m.ts DESC,m.seq DESC LIMIT ?")
		args = append(args, remaining+1)
		stmt = sb.String()
	} else {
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

	rows, err := s.db.QueryContext(ctx, stmt, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		if len(res.Items) == limit {
			res.Next = cursor('m', matchTS, matchSeq)
			break
		}
		m, n, err := scanMessage(rows)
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
	var when int64
	err := s.db.QueryRowContext(ctx, `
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
	gen, ext, usable := s.epoch.readToken()
	if usable {
		if when, ok := s.cache.getNextExpiry(gen, ext); ok {
			return when, nil
		}
		meta, err := s.loadMeta(ctx, gen, ext)
		if err != nil {
			return 0, err
		}
		return meta.nextExpiry, nil
	}
	return s.queryNextExpiry(ctx)
}
