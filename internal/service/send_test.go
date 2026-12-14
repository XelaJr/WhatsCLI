package service

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const chatID = "34600000000@s.whatsapp.net"

type testIndex struct {
	Index
	m   model.Message
	ttl uint32
}

func (d *testIndex) Chat(_ context.Context, id string) (model.Chat, error) {
	if id != chatID {
		return model.Chat{}, model.ErrNotFound
	}
	return model.Chat{ID: id, Expiration: &d.ttl}, nil
}
func (d *testIndex) Reserve(_ context.Context, key string, m model.Message) (model.Message, bool, error) {
	if d.m.ID != "" {
		if d.m.Text != m.Text {
			return model.Message{}, false, model.ErrConflict
		}
		return d.m, false, nil
	}
	d.m = m
	return d.m, true, nil
}
func (d *testIndex) Apply(_ context.Context, b model.Batch) error {
	if len(b.Messages) > 0 {
		d.m = b.Messages[0]
	}
	if len(b.Receipts) > 0 {
		d.m.Status = b.Receipts[0].Status
	}
	return nil
}

type testTransport struct {
	calls  atomic.Int64
	result error
	ttl    uint32
}

func (t *testTransport) NewMessageID() string { return "A1" }
func (t *testTransport) Send(ctx context.Context, m model.Message, reply *model.Message, ttl uint32) (int64, error) {
	t.calls.Add(1)
	t.ttl = ttl
	return time.Now().Unix(), t.result
}

func TestSendDeduplication(t *testing.T) {
	for _, tc := range []struct {
		name   string
		err    error
		status string
		result error
	}{
		{"success", nil, "sent", nil},
		{"lost_ack", context.DeadlineExceeded, "unknown", model.ErrUnknown},
		{"denied", model.ErrForbidden, "failed", model.ErrForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := &testIndex{ttl: 60}
			s := New(db)
			tx := &testTransport{result: tc.err}
			s.Attach(tx, model.Status{Linked: true, Online: true, Synced: true, State: "online"})
			req := model.SendRequest{ChatID: chatID, Text: "Buenos días", Key: "abc"}
			first, err := s.Send(t.Context(), req)
			if !errors.Is(err, tc.result) || db.m.Status != tc.status || first.ExpiresAt == 0 {
				t.Fatal(err, db.m.Status)
			}
			var wg sync.WaitGroup
			for range 50 {
				wg.Go(func() {
					got, err := s.Send(t.Context(), req)
					if tc.err == nil && (err != nil || first != got) {
						t.Error("wrong repeated result", err)
					}
					if tc.status == "unknown" && !errors.Is(err, model.ErrUnknown) {
						t.Error("uncertain send acknowledged", err)
					}
					if tc.status == "failed" && !errors.Is(err, model.ErrRejected) {
						t.Error("failed send acknowledged", err)
					}
				})
			}
			wg.Wait()
			req.Text = "Otro mensaje"
			if _, err := s.Send(t.Context(), req); !errors.Is(err, model.ErrConflict) {
				t.Fatal(err)
			}
			if tx.calls.Load() != 1 || tx.ttl != 60 {
				t.Fatal("send was duplicated or lost its expiration")
			}
		})
	}
}

func TestValidation(t *testing.T) {
	for _, id := range []string{"-7@s.whatsapp.net", " \n", "123@broadcast", "123:2@s.whatsapp.net", "123@g.us\u200d", "@"} {
		if ValidChatID(id) {
			t.Errorf("accepted id %q", id)
		}
	}
	for _, id := range []string{"120400987650000@g.us", "123-456@g.us", "111@lid", chatID} {
		if !ValidChatID(id) {
			t.Errorf("rejected id %q", id)
		}
	}
	for _, text := range []string{"", "  ", "\x00", "a\x1b[31m", "\xe0", "\u202eabc", "\u2066abc", "texto\r", strings.Repeat("x", model.MaxTextBytes+1)} {
		if ValidateSend(model.SendRequest{Text: text, ChatID: chatID}) == nil {
			t.Error("accepted invalid text")
		}
	}
	if err := ValidateSend(model.SendRequest{Text: "Hola 👩‍💻\n¿Qué tal?", ChatID: chatID, Key: "agent-1:abcd"}); err != nil {
		t.Fatal(err)
	}
}

func TestRevocationAndSubscription(t *testing.T) {
	s := New(&testIndex{})
	ctx, cancel := context.WithCancel(t.Context())
	sub := s.Subscribe(ctx)
	s.SetStatus(model.Status{State: "pairing", QR: "internal"})
	s.SetStatus(model.Status{State: "online", Linked: true, Online: true, QR: "stale"})
	if len(sub) != 1 {
		t.Fatal("events not coalesced")
	}
	<-sub
	if st, _ := s.Status(ctx); st.QR != "" {
		t.Fatal("stale QR")
	}
	if err := WaitReady(ctx, s, false); err != nil {
		t.Fatal(err)
	}
	s.SetStatus(model.Status{State: "logged_out"})
	s.SetStatus(model.Status{State: "online", Linked: true, Online: true})
	if _, err := s.Chat(ctx, chatID); !errors.Is(err, model.ErrUnlinked) {
		t.Fatal("late reconnect accepted", err)
	}
	cancel()
	for range sub {
	}
}

type revokingIndex struct {
	Index
	s *Service
}

func (d *revokingIndex) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	d.s.SetStatus(model.Status{State: "logged_out"})
	return model.Chats{Items: []model.Chat{{Name: "private"}}}, nil
}

func TestRevocationDuringRead(t *testing.T) {
	db := &revokingIndex{}
	s := New(db)
	db.s = s
	s.SetStatus(model.Status{Linked: true})
	out, err := s.Chats(t.Context(), model.ChatQuery{})
	if !errors.Is(err, model.ErrUnlinked) || len(out.Items) != 0 {
		t.Fatal("data returned after revocation")
	}
}

func TestWaitForPendingChanges(t *testing.T) {
	db := &testIndex{}
	s := New(db)
	tx := &testTransport{}
	s.Attach(tx, model.Status{Linked: true, Online: true, State: "online"})
	if _, err := s.Send(t.Context(), model.SendRequest{ChatID: chatID, Text: "hola", Key: "id"}); !errors.Is(err, model.ErrSyncing) || tx.calls.Load() != 0 || db.m.ID != "" {
		t.Fatal("reserved before sync", err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- WaitReady(ctx, s, true) }()
	s.SetStatus(model.Status{Linked: true, Online: true, Synced: true, State: "online"})
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	s.SetStatus(model.Status{Linked: true, State: "offline"})
	if err := WaitReady(ctx, s, true); !errors.Is(err, model.ErrOffline) {
		t.Fatal(err)
	}
}
