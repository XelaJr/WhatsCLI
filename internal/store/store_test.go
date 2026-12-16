package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const (
	directID = "110011@s.whatsapp.net"
	otherID  = "110022@s.whatsapp.net"
	groupID  = "111222333@g.us"
	lidID    = "665544@lid"
)

func inbound(jid, mid, content string, ts int64) model.Message {
	return model.Message{ChatID: jid, ID: mid, SenderID: directID, Sender: "Álex", Timestamp: ts, Kind: "text", Text: content}
}

func apply(t testing.TB, s *Store, b model.Batch) {
	t.Helper()
	if err := s.Apply(t.Context(), b); err != nil {
		t.Fatal(err)
	}
}

func chat(t testing.TB, s *Store, jid string) model.Chat {
	t.Helper()
	c, err := s.Chat(t.Context(), jid)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func message(t testing.TB, s *Store, jid, mid string) model.Message {
	t.Helper()
	m, err := s.Message(t.Context(), jid, mid)
	if err != nil {
		t.Fatal(err)
	}
	return m
}

func searchIDs(t testing.TB, s *Store, jid, q string, expected ...string) {
	t.Helper()
	result, err := s.Messages(t.Context(), model.MessageQuery{ChatID: jid, Query: q})
	if err != nil {
		t.Fatal(err)
	}
	got := make([]string, len(result.Items))
	for i, m := range result.Items {
		got[i] = m.ID
	}
	if !slices.Equal(got, expected) {
		t.Fatalf("query %q got %v, want %v", q, got, expected)
	}
}

func TestHistoryAndLiveDeduplication(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	apply(t, s, model.Batch{Contacts: []model.Chat{
		{ID: directID, Name: "José Álvarez", NamePriority: 3},
		{ID: otherID, Name: "Sin mensajes", NamePriority: 3},
	}})
	chats, err := s.Chats(ctx, model.ChatQuery{})
	if err != nil || chats.Items == nil || len(chats.Items) != 0 {
		t.Fatal("address book entries created chats", chats, err)
	}
	history := model.Batch{
		History:  true,
		Chats:    []model.Chat{{ID: directID, Name: "Pepe", NamePriority: 1, Unread: 2, Timestamp: 20}},
		Messages: []model.Message{inbound(directID, "a", "antes", 10), inbound(directID, "b", "después", 20)},
	}
	apply(t, s, history)
	apply(t, s, history)
	c := chat(t, s, directID)
	if c.Name != "José Álvarez" || c.Unread != 2 || c.Preview != "después" || c.Group || c.Timestamp != 20 {
		t.Fatalf("unexpected metadata: %#v", c)
	}
	if got := message(t, s, directID, "a"); got.Sender != c.Name {
		t.Fatal("saved name not used", got)
	}
	if err := s.MarkRead(ctx, directID); err != nil {
		t.Fatal(err)
	}
	apply(t, s, history)
	if c := chat(t, s, directID); c.Unread != 0 {
		t.Fatal("history undid a local read", c)
	}
	live := model.Batch{Messages: []model.Message{
		inbound(directID, "c", "uno", 30),
		inbound(directID, "d", "dos", 30),
		inbound(groupID, "d", "grupo", 40),
	}}
	apply(t, s, live)
	apply(t, s, live)
	searchIDs(t, s, directID, "", "a", "b", "c", "d")
	if got := chat(t, s, directID); got.Unread != 2 || got.Preview != "dos" || got.Timestamp != 30 {
		t.Fatal(got)
	}
	apply(t, s, model.Batch{MarkRead: map[string]int64{directID: 29, groupID: 40}})
	if got := chat(t, s, directID); got.Unread != 2 {
		t.Fatal("old read receipt cleared a newer message", got)
	}
	for q, want := range map[model.ChatQuery]string{
		{Filter: "unread"}: directID, {Filter: "direct"}: directID, {Filter: "group"}: groupID,
		{Query: "osÉ aLVA"}: directID, {Query: "22233"}: groupID,
	} {
		result, err := s.Chats(ctx, q)
		if err != nil || len(result.Items) != 1 || result.Items[0].ID != want {
			t.Fatalf("filter %#v: %#v, %v", q, result, err)
		}
	}
	all, err := s.Chats(ctx, model.ChatQuery{})
	if err != nil || len(all.Items) != 2 || all.Items[0].ID != groupID || !all.Items[0].Group {
		t.Fatal(all, err)
	}
}

func TestStablePagination(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	b := model.Batch{History: true}
	for i := 0; i < 137; i++ {
		id := fmt.Sprintf("%03d", i)
		b.Messages = append(b.Messages, inbound(directID, id, "coincidencia", 100), inbound(id+"@lid", id, "otro", 100))
	}
	apply(t, s, b)
	for _, query := range []string{"", "coincide"} {
		var got []string
		q := model.MessageQuery{ChatID: directID, Limit: 9, Query: query}
		for {
			result, err := s.Messages(ctx, q)
			if err != nil || len(result.Items) == 0 || len(result.Items) > 9 {
				t.Fatal(err, len(result.Items))
			}
			for _, m := range slices.Backward(result.Items) {
				got = append(got, m.ID)
			}
			if query == "" && q.Cursor == "" {
				apply(t, s, model.Batch{Messages: []model.Message{inbound(directID, "new", "nuevo", 101)}})
			}
			if result.Next == "" {
				break
			}
			q.Cursor = result.Next
		}
		if len(got) != 137 {
			t.Fatal("pagination lost rows", len(got))
		}
		for i, id := range got {
			if id != fmt.Sprintf("%03d", 136-i) {
				t.Fatal("incorrect order", i, id)
			}
		}
	}
	seen := map[string]bool{}
	q := model.ChatQuery{Limit: 11}
	for {
		result, err := s.Chats(ctx, q)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range result.Items {
			if seen[c.ID] {
				t.Fatal("duplicate chat", c.ID)
			}
			seen[c.ID] = true
		}
		if result.Next == "" {
			break
		}
		q.Cursor = result.Next
	}
	if len(seen) != 138 {
		t.Fatal("missing chat", len(seen))
	}
	result, err := s.Messages(ctx, model.MessageQuery{ChatID: directID})
	if err != nil || len(result.Items) != DefaultLimit || result.Next == "" {
		t.Fatal("bad default", err)
	}
}

func TestSearchAndValidation(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	apply(t, s, model.Batch{Messages: []model.Message{
		inbound(groupID, "f1", "Día de café en Málaga", 10),
		inbound(directID, "f2", "Mañana en Malaga", 20),
		inbound(groupID, "f3", "Un café juntos", 30),
		inbound(groupID, "f4", "OR NEAR AND NOT", 40),
	}})
	searchIDs(t, s, "", "maLA", "f1", "f2")
	searchIDs(t, s, "", "MAÑAN", "f2")
	searchIDs(t, s, "", "cafe dia", "f1")
	searchIDs(t, s, groupID, "CAFÉ", "f1", "f3")
	searchIDs(t, s, groupID, "CafÉ * OR")
	searchIDs(t, s, "", "OR NEAR", "f4")
	searchIDs(t, s, "", "' OR 1=1 --")
	searchIDs(t, s, "", "DÍÁ + MÁLA *", "f1")
	searchIDs(t, s, otherID, "")
	for _, q := range []model.MessageQuery{
		{}, {Query: "*()"}, {ChatID: directID, Limit: -1}, {Query: "a", Limit: 201},
		{Query: "a", Cursor: cursor('c', 1, 1)}, {Query: "x", Cursor: cursor('m', -1, 1)},
		{Query: "a", Cursor: strings.Repeat("x", 1024)}, {Query: strings.Repeat("f", 257)},
		{Query: strings.Repeat("x ", 17)}, {Query: "a\x00b"}, {Query: "\xff"},
	} {
		if _, err := s.Messages(ctx, q); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("accepted unsafe query %+v: %v", q, err)
		}
	}
	for _, q := range []model.ChatQuery{{Filter: "bad"}, {Limit: 201}, {Cursor: "bad"}, {Query: "\x00"}} {
		if _, err := s.Chats(ctx, q); !errors.Is(err, model.ErrInvalid) {
			t.Fatalf("accepted invalid chat query %+v: %v", q, err)
		}
	}
}

func TestRollbackAndClear(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	err := s.Apply(ctx, model.Batch{Messages: []model.Message{inbound(groupID, "ok", "primero", 10), {ChatID: groupID}}})
	if !errors.Is(err, model.ErrInvalid) {
		t.Fatal(err)
	}
	searchIDs(t, s, "", "primero")
	if _, err := s.Chat(ctx, groupID); !errors.Is(err, model.ErrNotFound) {
		t.Fatal(err)
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if err := s.Apply(cancelled, model.Batch{}); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if _, err := s.DB().ExecContext(ctx, "CREATE TABLE third_party(value INTEGER); INSERT INTO third_party VALUES (1)"); err != nil {
		t.Fatal(err)
	}
	apply(t, s, model.Batch{Messages: []model.Message{inbound(groupID, "ok", "primero", 10)},
		Aliases: map[string]string{lidID: directID}, Locked: map[string]bool{directID: true}})
	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	searchIDs(t, s, "", "primero")
	for _, tbl := range []string{"wc_chats", "wc_messages", "wc_overrides", "wc_aliases", "wc_sends", "wc_expired"} {
		var n int
		if err := s.DB().QueryRowContext(ctx, "SELECT count(*) FROM "+tbl).Scan(&n); err != nil || n != 0 {
			t.Fatal(tbl, n, err)
		}
	}
	var n int
	if err := s.DB().QueryRowContext(ctx, "SELECT count(*) FROM third_party").Scan(&n); err != nil || n != 1 {
		t.Fatal("unrelated table modified", err)
	}
	apply(t, s, model.Batch{Messages: []model.Message{inbound(lidID, "fresh", "nuevo", 40)}})
	searchIDs(t, s, lidID, "nuevo", "fresh")
}

func TestExpiryAndTimers(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	now := time.Now().Unix()
	expired := inbound(groupID, "expired", "secreto", now-100)
	expired.ExpiresAt = now - 10
	timer := uint32(7200)
	apply(t, s, model.Batch{
		Chats:    []model.Chat{{ID: groupID, Expiration: &timer, TimerVersion: now - 50}},
		Messages: []model.Message{expired, inbound(groupID, "old", "normal", now-1000), inbound(groupID, "live", "secreto", now)},
	})
	searchIDs(t, s, "", "secreto", "live")
	if got := message(t, s, groupID, "live"); got.ExpiresAt != now+7200 {
		t.Fatal(got)
	}
	if got := message(t, s, groupID, "old"); got.ExpiresAt != 0 {
		t.Fatal(got)
	}
	if next, err := s.NextExpiry(ctx); err != nil || next != now+7200 {
		t.Fatal(next, err)
	}
	timer = 0
	apply(t, s, model.Batch{Chats: []model.Chat{{ID: groupID, Expiration: &timer, TimerVersion: now - 100}}})
	if got := chat(t, s, groupID); got.Expiration == nil || *got.Expiration != 7200 {
		t.Fatal("old timer displaced new", got)
	}
	apply(t, s, model.Batch{Chats: []model.Chat{{ID: groupID, Expiration: &timer, TimerVersion: now}}})
	if got := chat(t, s, groupID); got.Expiration == nil || *got.Expiration != 0 {
		t.Fatal("timer failed to turn off", got)
	}
	if _, err := s.DB().ExecContext(ctx, "UPDATE wc_messages SET expires=unixepoch()-1 WHERE mid='live'"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Message(ctx, groupID, "live"); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("expired visible", err)
	}
	searchIDs(t, s, "", "secreto")
	if got := chat(t, s, groupID); got.Preview != "normal" {
		t.Fatal("expired preview", got)
	}
	if n, err := s.PurgeExpired(ctx); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if next, err := s.NextExpiry(ctx); err != nil || next != 0 {
		t.Fatal(next, err)
	}
	if got := chat(t, s, groupID); got.Unread != 1 {
		t.Fatal("badge not decremented", got)
	}
}

func TestExpiredBodiesCannotReturnInIncompleteHistory(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	now := time.Now().Unix()
	expired := inbound(lidID, "expired", "anterior", now-100)
	expired.SenderID = lidID
	expired.ExpiresAt = now - 20
	pending := inbound(groupID, "soon", "temporal", now-50)
	pending.ExpiresAt = now + 200
	apply(t, s, model.Batch{Messages: []model.Message{expired, pending}})
	if _, err := s.DB().ExecContext(ctx, "UPDATE wc_messages SET expires=unixepoch()-1 WHERE mid='soon'"); err != nil {
		t.Fatal(err)
	}
	if rows, err := s.PurgeExpired(ctx); err != nil || rows != 1 {
		t.Fatal(rows, err)
	}
	expired.ExpiresAt = 0
	pending.ExpiresAt = 0
	apply(t, s, model.Batch{History: true, Messages: []model.Message{expired, pending}})
	searchIDs(t, s, "", "anterior")
	searchIDs(t, s, "", "temporal")
	// The same account can be addressed by phone after the original LID.
	expired.ChatID = directID
	expired.SenderID = directID
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}, History: true, Messages: []model.Message{expired}})
	searchIDs(t, s, directID, "")
	// A different author cannot use an expired spoof to suppress an original.
	pending.SenderID = otherID
	apply(t, s, model.Batch{History: true, Messages: []model.Message{pending}})
	searchIDs(t, s, groupID, "temporal", "soon")
}

func TestSearchIndexIntegrity(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	for i := 0; i < 1000; i += 500 {
		apply(t, s, fixture(i, 500))
	}
	result, err := s.Messages(ctx, model.MessageQuery{Query: "oficina", Limit: 20})
	if err != nil || len(result.Items) != 20 || result.Next == "" {
		t.Fatal("common term search failed", err)
	}
	next, err := s.Messages(ctx, model.MessageQuery{Query: "oficina", Limit: 20, Cursor: result.Next})
	if err != nil || len(next.Items) != 20 || next.Items[19].Timestamp >= result.Items[0].Timestamp {
		t.Fatal("common term ordering failed", err)
	}
	check := func() {
		t.Helper()
		if _, err := s.DB().ExecContext(ctx, "INSERT INTO wc_search(wc_search) VALUES('integrity-check')"); err != nil {
			t.Fatal("FTS", err)
		}
		var answer string
		if err := s.DB().QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&answer); err != nil || answer != "ok" {
			t.Fatal(answer, err)
		}
	}
	check()
	apply(t, s, model.Batch{Messages: []model.Message{{ChatID: "00000@lid", ID: "1", Kind: "deleted", Timestamp: 1800000000}}})
	check()
	// Overlapping phone/LID history exercises UPDATE OR IGNORE and both
	// FTS triggers for a duplicate protocol ID.
	apply(t, s, model.Batch{Messages: []model.Message{inbound(directID, "501", "Duplicado sintético", 1700000501)}})
	apply(t, s, model.Batch{Aliases: map[string]string{"00001@lid": directID}})
	check()
	searchIDs(t, s, directID, "duplicado", "501")
	apply(t, s, model.Batch{Locked: map[string]bool{directID: true}})
	check()
	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	check()
}

func TestUnreadTiesAndHistoryReplay(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	old := inbound(groupID, "old", "ya leído", 100)
	current := inbound(groupID, "current", "sin leer", 100)
	revoke := func(m model.Message) {
		m.Kind = "deleted"
		m.Timestamp = 101
		apply(t, s, model.Batch{Messages: []model.Message{m}})
	}
	apply(t, s, model.Batch{Messages: []model.Message{old}})
	if err := s.MarkRead(ctx, groupID); err != nil {
		t.Fatal(err)
	}
	apply(t, s, model.Batch{Messages: []model.Message{current}})
	revoke(old)
	if got := chat(t, s, groupID); got.Unread != 1 {
		t.Fatalf("removed new badge with earlier revoke: %+v", got)
	}
	revoke(current)
	if got := chat(t, s, groupID); got.Unread != 0 {
		t.Fatalf("stale unread badge: %+v", got)
	}
	history := model.Batch{History: true, Chats: []model.Chat{{ID: directID, Unread: 1, Timestamp: 200}}, Messages: []model.Message{inbound(directID, "hist", "historial", 200)}}
	apply(t, s, history)
	revoke(history.Messages[0])
	apply(t, s, history)
	if got := chat(t, s, directID); got.Unread != 0 {
		t.Fatal("old history restored badge for a revoked message", got)
	}
}

func TestPreviewTracksUpdatedBatchMessages(t *testing.T) {
	s := testStore(t)
	mine := outbound("mine", "enviado")
	mine.Timestamp = 100
	echo := mine
	echo.Status, echo.Timestamp = "sent", 120
	other := inbound(directID, "other", "recibido", 110)
	apply(t, s, model.Batch{Messages: []model.Message{mine, other, echo}})
	if c := chat(t, s, directID); c.Preview != mine.Text || c.Timestamp != echo.Timestamp {
		t.Errorf("preview did not follow the confirmed message: %+v", c)
	}
	first := inbound(directID, "temp", "temporal", 130)
	timed := first
	timed.ExpiresAt = time.Now().Unix() + 3600
	apply(t, s, model.Batch{Messages: []model.Message{first, timed}})
	var expiry int64
	if err := s.DB().QueryRowContext(t.Context(), "SELECT preview_exp FROM wc_chats WHERE jid=?", directID).Scan(&expiry); err != nil || expiry != timed.ExpiresAt {
		t.Fatalf("preview did not inherit the timer: got %d, want %d, err=%v", expiry, timed.ExpiresAt, err)
	}
}
