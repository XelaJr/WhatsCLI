package app

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"github.com/zalando/go-keyring"
)

func TestDemoCommands(t *testing.T) {
	dir, err := os.MkdirTemp("", "wc-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	ctx := t.Context()
	host, err := Open(ctx, Options{Dir: dir, Demo: true, ShareSend: true})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	client, err := Open(ctx, Options{Dir: dir, Demo: true})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if !client.Remote || client.ReadOnly {
		t.Fatal("did not join demo")
	}
	page, err := client.API.Chats(ctx, model.ChatQuery{Limit: 2})
	if err != nil || len(page.Items) != 2 || page.Next == "" || page.Items[0].ID != demo.PrimaryChat {
		t.Fatal(page, err)
	}
	if _, err = client.API.Messages(ctx, model.MessageQuery{ChatID: demo.PrimaryChat, Limit: 5}); err != nil {
		t.Fatal(err)
	}
	const text = "Mensaje irrepetible de integración"
	req := model.SendRequest{ChatID: demo.PrimaryChat, Key: "sample", Text: text}
	m, err := client.API.Send(ctx, req)
	if err != nil || m.Status != "sent" {
		t.Fatal(m, err)
	}
	again, err := host.API.Send(ctx, req)
	if err != nil || again.ID != m.ID || again.Status != "sent" {
		t.Fatal("duplicate send", again, err)
	}
	req.Text += "!"
	if _, err = client.API.Send(ctx, req); !errors.Is(err, model.ErrConflict) {
		t.Fatal(err)
	}
	hits, err := host.API.Messages(ctx, model.MessageQuery{Query: "irrepetible integracion"})
	if err != nil || len(hits.Items) != 1 || hits.Items[0].Text != text {
		t.Fatal(hits, err)
	}
	if err = client.API.MarkRead(ctx, demo.PrimaryChat); err != nil {
		t.Fatal(err)
	}
	c, err := client.API.Chat(ctx, demo.PrimaryChat)
	if err != nil || c.Unread != 0 {
		t.Fatal(c, err)
	}
	files, _ := os.ReadDir(host.tmp)
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(host.tmp, f.Name()))
		if err != nil || bytes.Contains(data, []byte(text)) {
			t.Fatal("plaintext message detected", err)
		}
	}
	if err = host.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(host.tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("demo files left behind", err)
	}
	if _, err = client.API.Status(ctx); err == nil {
		t.Fatal("reattached silently")
	}
	if _, err = Open(ctx, Options{Dir: dir}); !errors.Is(err, vault.ErrEmpty) {
		t.Fatal("demo created a real profile", err)
	}
}

func TestOfflineSession(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	dir := filepath.Join(t.TempDir(), "offline")
	if _, err := Open(ctx, Options{Dir: dir}); !errors.Is(err, vault.ErrEmpty) {
		t.Fatal(err)
	}
	s, err := Open(ctx, Options{Dir: dir, AllowPair: true})
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	st, err := s.API.Status(ctx)
	if err != nil || st.Linked || st.QR != "" || st.Online {
		t.Fatal(st, err)
	}
	if _, err = Open(ctx, Options{Dir: dir, Exclusive: true}); !errors.Is(err, vault.ErrBusy) {
		t.Fatal(err)
	}
	if err = Forget(dir); !errors.Is(err, vault.ErrBusy) {
		t.Fatal(err)
	}
	if err = s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err = Open(ctx, Options{Dir: dir, Online: true}); !errors.Is(err, model.ErrUnlinked) {
		t.Fatal(err)
	}
	if err = Forget(dir); err != nil {
		t.Fatal(err)
	}
	files, _ := os.ReadDir(dir)
	if len(files) != 0 {
		t.Fatal("forget left profile files")
	}
}
