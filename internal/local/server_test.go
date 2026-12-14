package local

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type stub struct {
	model.Access
	sent    atomic.Int64
	changes chan struct{}
}

func (s *stub) Status(context.Context) (model.Status, error) {
	return model.Status{State: "pairing", QR: "never-export-qr"}, nil
}
func (s *stub) Send(ctx context.Context, r model.SendRequest) (model.Message, error) {
	s.sent.Add(1)
	return model.Message{ID: "abc"}, nil
}
func (s *stub) Chats(ctx context.Context, q model.ChatQuery) (model.Chats, error) {
	if q.Query != "" {
		return model.Chats{}, errors.New("private SQL details")
	}
	return model.Chats{Items: []model.Chat{{Name: "Café"}}}, nil
}
func (s *stub) Subscribe(ctx context.Context) <-chan struct{} { return s.changes }

func socket(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "wc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	return filepath.Join(dir, "local.sock")
}

func TestSharedProfile(t *testing.T) {
	path := socket(t)
	api := &stub{changes: make(chan struct{}, 1)}
	ctx := t.Context()
	server, err := Listen(ctx, path, api, false)
	if err != nil {
		t.Fatal(err)
	}
	defer server.Close()
	client, err := Connect(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if client.Writable {
		t.Fatal("unrequested write capability")
	}
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("socket permissions", err)
	}
	st, err := client.Status(ctx)
	if err != nil || st.QR != "" || st.State != "pairing" {
		t.Fatal("QR escaped", err)
	}
	if _, err = client.Chats(ctx, model.ChatQuery{Query: "oops"}); err != model.ErrInternal {
		t.Fatal("raw error on wire", err)
	}
	if _, err = client.Send(ctx, model.SendRequest{}); err != model.ErrForbidden || api.sent.Load() != 0 {
		t.Fatal("write permitted")
	}
	if err = client.MarkRead(ctx, "any"); err != model.ErrForbidden {
		t.Fatal("read marker allowed")
	}
	var wg sync.WaitGroup
	for range 10 {
		wg.Go(func() {
			for range 5 {
				page, err := client.Chats(ctx, model.ChatQuery{})
				if err != nil || len(page.Items) != 1 || page.Items[0].Name != "Café" {
					t.Error("wrong page", err)
					return
				}
			}
		})
	}
	wg.Wait()
	changes := client.Subscribe(ctx)
	next := func() {
		select {
		case _, ok := <-changes:
			if !ok {
				t.Fatal("unexpected subscription close")
			}
		case <-time.After(2 * time.Second):
			t.Fatal("missing event")
		}
	}
	next()
	api.changes <- struct{}{}
	next()
	server.Close()
	select {
	case _, ok := <-changes:
		if ok {
			t.Fatal("dangling stream")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("subscription leaked")
	}
	second, err := Listen(ctx, path, api, true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if _, err = client.Send(ctx, model.SendRequest{}); err != ErrClosed || api.sent.Load() != 0 {
		t.Fatal("wrong session after restart", err)
	}
	other, err := Connect(ctx, path)
	if err != nil || !other.Writable {
		t.Fatal(err)
	}
	m, err := other.Send(ctx, model.SendRequest{ChatID: "example"})
	if err != nil || m.ID != "abc" || api.sent.Load() != 1 {
		t.Fatal("send failed", err)
	}
}

func TestRejectUnexpectedPathsAndMethods(t *testing.T) {
	ctx := t.Context()
	path := socket(t)
	if err := os.WriteFile(path, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(ctx, path, &stub{}, false); err != ErrSocket {
		t.Fatal("socket replaced ordinary file")
	}
	if data, _ := os.ReadFile(path); string(data) != "preserve" {
		t.Fatal("regular file modified")
	}
	path = socket(t)
	s, err := Listen(ctx, path, &stub{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := net.Dial("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	_ = json.NewEncoder(c).Encode(request{Method: "logout", Generation: s.generation, Version: version})
	var r response
	if err = json.NewDecoder(c).Decode(&r); err != nil || r.Code != "invalid_input" {
		t.Fatal("logout over shared channel", err)
	}
}
