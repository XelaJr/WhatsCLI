package local

import (
	"context"
	"encoding/json"
	"errors"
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
	checkEndpoint(t, path)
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

func TestRejectUnexpectedMethods(t *testing.T) {
	ctx := t.Context()
	path := socket(t)
	s, err := Listen(ctx, path, &stub{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	c, err := dial(ctx, path)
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

func TestConnectOneShotAndDemoGuard(t *testing.T) {
	ctx := t.Context()
	path := socket(t)
	api := &stub{changes: make(chan struct{}, 1)}
	s, err := Listen(ctx, path, api, true)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()

	// Matching demo=false succeeds in 1 RTT and pins generation for subsequent calls.
	c, err := ConnectOneShot(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	st, err := c.Status(ctx)
	if err != nil || st.State != "pairing" || st.QR != "" {
		t.Fatalf("one-shot status failed: %+v %v", st, err)
	}
	if !c.Writable || c.Demo {
		t.Fatalf("one-shot did not populate host capabilities: writable=%v demo=%v", c.Writable, c.Demo)
	}
	page, err := c.Chats(ctx, model.ChatQuery{})
	if err != nil || len(page.Items) != 1 || page.Items[0].Name != "Café" {
		t.Fatalf("follow-up call on pinned one-shot client failed: %+v %v", page, err)
	}

	// Mismatched demo=true is rejected BEFORE executing the method on the server.
	wrong, err := ConnectOneShot(ctx, path, true)
	if err != nil {
		t.Fatal(err)
	}
	defer wrong.Close()
	if _, err := wrong.Status(ctx); !errors.Is(err, model.ErrForbidden) {
		t.Fatalf("demo mismatch not rejected: %v", err)
	}

	// Concurrent Close + calls must be race-free.
	c2, err := ConnectOneShot(ctx, path, false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() { _, _ = c2.Chats(ctx, model.ChatQuery{}) })
	}
	wg.Go(func() { _ = c2.Close() })
	wg.Wait()
}

// A 0.2.1 host rejects unknown fields, closes the connection and expects
// a standalone hello before accepting any reads on a new connection.
func TestOneShotLegacyHost(t *testing.T) {
	for _, wantDemo := range []bool{false, true} {
		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		defer cancel()
		path := socket(t)
		ln, err := listen(path)
		if err != nil {
			t.Fatal(err)
		}
		defer ln.Close()
		const gen = "0123456789abcdef0123456789abcdef"
		done := make(chan error, 1)
		serve := func() error {
			conn, err := ln.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			var first request
			if err := json.NewDecoder(conn).Decode(&first); err != nil || !first.Hello || first.Method != "status" {
				return errors.New("expected status with a combined hello")
			}
			if err := json.NewEncoder(conn).Encode(response{Code: "invalid_input"}); err != nil {
				return err
			}
			conn.Close()
			conn, err = ln.Accept()
			if err != nil {
				return err
			}
			defer conn.Close()
			dec, enc := json.NewDecoder(conn), json.NewEncoder(conn)
			dec.DisallowUnknownFields()
			var req struct {
				Version            int
				Deadline           int64
				Method, Generation string
			}
			if err := dec.Decode(&req); err != nil || req.Method != "hello" {
				return errors.New("expected a standalone hello")
			}
			if err := enc.Encode(response{Generation: gen, Write: true}); err != nil {
				return err
			}
			if wantDemo {
				if dec.Decode(&req) == nil {
					return errors.New("demo mismatch must stop before retrying status")
				}
				return nil
			}
			if err := dec.Decode(&req); err != nil || req.Method != "status" || req.Generation != gen {
				return errors.New("expected a read pinned to the original host")
			}
			return enc.Encode(response{Status: &model.Status{State: "offline"}})
		}
		go func() { done <- serve() }()
		c, err := ConnectOneShot(ctx, path, wantDemo)
		if err != nil {
			t.Fatal(err)
		}
		status, err := c.Status(ctx)
		c.Close()
		if wantDemo {
			if !errors.Is(err, model.ErrForbidden) {
				t.Fatalf("demo mismatch: %v", err)
			}
		} else if err != nil || status.State != "offline" || !c.Writable {
			t.Fatalf("status: %+v, %v", status, err)
		}
		select {
		case err := <-done:
			if err != nil {
				t.Fatal(err)
			}
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		}
	}
}
