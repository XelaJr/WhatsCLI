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
	for _, tbl := range []string{"wc_chats", "wc_messages", "wc_overrides", "wc_aliases", "wc_sends"} {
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
