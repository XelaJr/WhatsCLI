package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

func outbound(id, text string) model.Message {
	return model.Message{ChatID: directID, ID: id, Text: text, Kind: "text", FromMe: true, Timestamp: time.Now().Unix(), Status: "pending"}
}

func TestReservationSurvivesRestartAndLostAck(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(testutil.PrivateDir(t), "outbox.db")
	key := testKey()
	s := openTest(t, path, key)
	msg := outbound("x", "hola")
	first, ok, err := s.Reserve(ctx, "operation-1", msg)
	if err != nil || !ok || first != msg {
		t.Fatal(first, ok, err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = openTest(t, path, key)
	retry := outbound("y", "hola")
	got, ok, err := s.Reserve(ctx, "operation-1", retry)
	if err != nil || ok || got.ID != "x" || got.Status != "unknown" {
		t.Fatal(got, ok, err)
	}
	for _, change := range []func(*model.Message){
		func(m *model.Message) { m.ChatID = groupID }, func(m *model.Message) { m.Text = "distinto" }, func(m *model.Message) { m.ReplyTo = "quote" },
	} {
		altered := retry
		change(&altered)
		if _, ok, err := s.Reserve(ctx, "operation-1", altered); ok || !errors.Is(err, model.ErrConflict) {
			t.Fatal(ok, err)
		}
	}
	msg.Status = "sent"
	msg.Timestamp += 2
	apply(t, s, model.Batch{Messages: []model.Message{msg}})
	if got := message(t, s, directID, "x"); got != msg {
		t.Fatal("send confirmation", got)
	}
	for _, status := range []string{"delivered", "read", "unknown", "failed", "sent", "delivered"} {
		apply(t, s, model.Batch{Receipts: []model.Receipt{{ChatID: directID, IDs: []string{"x"}, Status: status}}})
	}
	apply(t, s, model.Batch{Messages: []model.Message{msg}})
	if got, ok, err := s.Reserve(ctx, "operation-1", retry); err != nil || ok || got.ID != "x" || got.Status != "read" {
		t.Fatal(got, ok, err)
	}
	if _, ok, err := s.Reserve(ctx, "", retry); err != nil || !ok {
		t.Fatal("empty key should dispatch", err)
	}
	if _, ok, err := s.Reserve(ctx, "different", retry); ok || !errors.Is(err, model.ErrConflict) {
		t.Fatal("duplicate protocol ID", err)
	}
	apply(t, s, model.Batch{ClearBefore: map[string]int64{directID: msg.Timestamp}})
	retry.Timestamp = msg.Timestamp + 1
	if _, ok, err := s.Reserve(ctx, "operation-1", retry); ok || !errors.Is(err, model.ErrConflict) {
		t.Fatal("purged key reused", err)
	}
	if err := s.Clear(ctx); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := s.Reserve(ctx, "operation-1", retry); err != nil || !ok {
		t.Fatal("key retained after account change", err)
	}
}

func TestConcurrentReservations(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	var dispatches atomic.Int64
	var wg sync.WaitGroup
	for i := range 64 {
		wg.Go(func() {
			m := outbound(fmt.Sprintf("test-%d", i), "solo una vez")
			got, ok, err := s.Reserve(ctx, "shared-key", m)
			if err != nil || got.Text != m.Text {
				t.Error(err, got)
				return
			}
			if ok {
				dispatches.Add(1)
			}
			result, err := s.Messages(ctx, model.MessageQuery{ChatID: directID})
			if err != nil || len(result.Items) != 1 || result.Items[0] != got {
				t.Error("wrong result", err, result)
			}
		})
	}
	wg.Wait()
	if dispatches.Load() != 1 {
		t.Fatal("multiple dispatches", dispatches.Load())
	}
}

func TestReservationAliasGuard(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	msg := outbound("a", "alias")
	msg.ChatID = lidID
	if _, ok, err := s.Reserve(ctx, "k", msg); err != nil || !ok {
		t.Fatal(err)
	}
	apply(t, s, model.Batch{Aliases: map[string]string{lidID: directID}})
	if _, ok, err := s.Reserve(ctx, "different", msg); ok || !errors.Is(err, model.ErrNotFound) {
		t.Fatal("redirected send", err)
	}
	msg.ChatID = directID
	if got, ok, err := s.Reserve(ctx, "k", msg); ok || err != nil || got.ChatID != directID || got.ID != "a" {
		t.Fatal(got, ok, err)
	}
}

func TestReserveRevalidatesReplyAndTimer(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	msg := outbound("x", "respuesta")
	msg.ReplyTo = "prev"
	apply(t, s, model.Batch{Messages: []model.Message{inbound(otherID, "prev", "otro chat", 10)}})
	if _, ok, err := s.Reserve(ctx, "op", msg); ok || !errors.Is(err, model.ErrNotFound) {
		t.Fatal("cross-chat quote", err)
	}
	timer := uint32(3600)
	apply(t, s, model.Batch{Chats: []model.Chat{{ID: directID, Expiration: &timer, TimerVersion: msg.Timestamp}}, Messages: []model.Message{inbound(directID, "prev", "destino", 10)}})
	got, ok, err := s.Reserve(ctx, "op", msg)
	if err != nil || !ok || got.ExpiresAt != msg.Timestamp+3600 {
		t.Fatal(got, ok, err)
	}
	apply(t, s, model.Batch{Messages: []model.Message{{ChatID: directID, ID: "prev", Kind: "deleted", Timestamp: 20}}})
	msg.ID = "y"
	if _, ok, err := s.Reserve(ctx, "fresh", msg); ok || !errors.Is(err, model.ErrNotFound) {
		t.Fatal("quoted revoked message", err)
	}
}

func TestSaveUploadNeedsLiveOriginalReservation(t *testing.T) {
	s := testStore(t)
	ctx := t.Context()
	reserve := func(id string) model.Message {
		m := outbound(id, "[Imagen]")
		m.Kind = "image"
		m.Media = &model.Media{Thumbnail: []byte("preview"), UploadSHA256: new([32]byte)}
		got, created, err := s.Reserve(ctx, id, m)
		if err != nil || !created {
			t.Fatal("reserve image", err)
		}
		return got
	}
	m := reserve("single")
	changed := m
	changed.Text += " extra"
	if err := s.SaveUpload(ctx, changed, nil, []byte("altered")); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("changed caption", err)
	}
	if err := s.SaveUpload(ctx, m, nil, []byte("first")); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUpload(ctx, m, nil, []byte("second")); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("overwrote the first upload", err)
	}
	if ref, err := s.MediaDownload(ctx, m); err != nil || string(ref) != "first" {
		t.Fatal("wrong download reference", err)
	}
	m = reserve("expired")
	m.ExpiresAt = m.Timestamp - 1
	if _, err := s.DB().Exec("UPDATE wc_messages SET expires=? WHERE mid=?", m.ExpiresAt, m.ID); err != nil {
		t.Fatal(err)
	}
	if err := s.SaveUpload(ctx, m, nil, []byte("late")); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("accepted after expiry", err)
	}
}
