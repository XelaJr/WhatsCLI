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
	"golang.org/x/text/unicode/norm"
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

func fold(value string) string {
	return strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Mn, r) {
			return -1
		}
		return unicode.ToLower(r)
	}, norm.NFD.String(value))
}

// Only pass generated terms to MATCH. FTS operators, wildcards, punctuation
// and quoted expressions from remote inputs can't change the query syntax.
func searchTerms(query string) (string, error) {
	words := strings.FieldsFunc(fold(query), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsNumber(r)
	})
	if len(words) == 0 || len(words) > MaxQueryWords {
		return "", model.ErrInvalid
	}
	return "body:" + strings.Join(words, "* body:") + "*", nil
}

const chatColumns = `
SELECT c.seq,c.jid,coalesce(nullif(c.name,''),c.jid),c.name_rank,c.is_group,c.unread,c.last_ts,c.timer,c.timer_version,
       c.locked<>0,c.visible,
       coalesce((SELECT CASE WHEN m.kind='deleted' THEN '[Mensaje eliminado]'
                             WHEN m.body='' THEN '['||m.kind||']'
                             ELSE substr(m.body,1,160) END
                 FROM wc_messages AS m
                 WHERE m.jid=c.jid AND (m.expires=0 OR m.expires>unixepoch())
                 ORDER BY m.ts DESC,m.seq DESC LIMIT 1),'')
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

func (s *Store) Chat(ctx context.Context, id string) (model.Chat, error) {
	if !validID(id) {
		return model.Chat{}, model.ErrInvalid
	}
	c, _, err := scanChat(s.db.QueryRowContext(ctx, chatColumns+`
		WHERE c.jid=coalesce((SELECT target FROM wc_aliases WHERE source=?1),?1)`, id))
	return c, err
}

func (s *Store) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	limit, ts, seq, err := page('c', q.Cursor, q.Query, q.Limit)
	if err != nil {
		return model.Chats{}, err
	}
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
	if text := fold(strings.TrimSpace(q.Query)); text != "" {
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
	return max(0, slices.Index(statuses[:], status))
}

const messageColumns = `
SELECT m.seq,m.jid,m.mid,m.sender_id,
       coalesce((SELECT name FROM wc_chats WHERE jid=m.sender_id AND locked=0 AND name_rank>=3 AND name<>''),m.sender),
       m.mine,m.ts,m.kind,m.body,m.status,m.reply_to,m.edited_at>0,m.expires
FROM wc_messages AS m`

func scanMessage(row scanner) (model.Message, int64, error) {
	var m model.Message
	var seq int64
	var status int
	err := row.Scan(&seq, &m.ChatID, &m.ID, &m.SenderID, &m.Sender, &m.FromMe, &m.Timestamp, &m.Kind,
		&m.Text, &status, &m.ReplyTo, &m.Edited, &m.ExpiresAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.Message{}, 0, model.ErrNotFound
	}
	if status >= 0 && status < len(statuses) {
		m.Status = statuses[status]
	}
	return m, seq, err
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
	if !validID(id) {
		return model.Message{}, model.ErrInvalid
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
	var match string
	if q.Query != "" {
		match, err = searchTerms(q.Query)
		if err != nil {
			return model.Messages{}, err
		}
	}
	var jid string
	if q.ChatID != "" {
		jid, err = s.unlockedChat(ctx, q.ChatID)
		if errors.Is(err, model.ErrNotFound) {
			return model.Messages{Items: []model.Message{}}, nil
		}
		if err != nil {
			return model.Messages{}, err
		}
		if match != "" {
			// Intersect the posting lists before collecting matching row IDs.
			// The separate equality check below remains authoritative.
			match = "chat_key:" + hex.EncodeToString([]byte(jid)) + " " + match
		}
	}
	stmt := messageColumns
	if match != "" && jid == "" {
		// SQLite cannot estimate MATCH selectivity. For a common term, walk
		// the time index until one page matches instead of decrypting and
		// sorting every matching message. Probe a bounded number of hits.
		var common bool
		err := s.db.QueryRowContext(ctx,
			"SELECT EXISTS(SELECT 1 FROM wc_search WHERE wc_search MATCH ? LIMIT 1 OFFSET 512)", match).Scan(&common)
		if err != nil {
			return model.Messages{}, err
		}
		if common {
			stmt += " INDEXED BY wc_messages_clock"
		}
	}
	stmt += " WHERE (m.expires=0 OR m.expires>unixepoch())"
	var args []any
	if match != "" {
		stmt += " AND m.seq IN (SELECT docid FROM wc_search WHERE wc_search MATCH ?)"
		args = append(args, match)
	}
	if jid != "" {
		stmt += " AND m.jid=?"
		args = append(args, jid)
	}
	if q.Cursor != "" {
		stmt += " AND (m.ts,m.seq)<(?,?)"
		args = append(args, ts, seq)
	}
	stmt += " ORDER BY m.ts DESC,m.seq DESC LIMIT ?"
	rows, err := s.db.QueryContext(ctx, stmt, append(args, limit+1)...)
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
		result.Items = append(result.Items, m)
		ts, seq = m.Timestamp, n
	}
	slices.Reverse(result.Items)
	return result, rows.Err()
}

// NextExpiry lets the service sleep until a deletion is due. Both MIN lookups
// use the partial expiry indexes, including when most messages never expire.
func (s *Store) NextExpiry(ctx context.Context) (int64, error) {
	var when int64
	err := s.db.QueryRowContext(ctx, `
		SELECT coalesce(min(next),0) FROM (
			SELECT min(expires) AS next FROM wc_messages WHERE expires>0
			UNION ALL SELECT min(gc) FROM wc_overrides WHERE gc>0
		)`).Scan(&when)
	return when, err
}
