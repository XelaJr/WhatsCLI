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
	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"github.com/zalando/go-keyring"
	"go.mau.fi/whatsmeow/proto/waAdv"
	"go.mau.fi/whatsmeow/store/sqlstore"
	"go.mau.fi/whatsmeow/types"
)

func TestDemoCommands(t *testing.T) {
	// Keep the socket path short on Unix and the empty profile private on Windows.
	dir, err := privatefs.TempDir()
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
	if _, ok := client.API.(model.ImageSource); ok || client.Display != nil || host.Display != nil {
		t.Fatal("shared client gained access to media or a demo retained display preferences")
	}
	page, err := client.API.Chats(ctx, model.ChatQuery{Limit: 2})
	if err != nil || len(page.Items) != 2 || page.Next == "" || page.Items[0].ID != demo.PrimaryChat {
		t.Fatal(page, err)
	}
	recent, err := client.API.Messages(ctx, model.MessageQuery{ChatID: demo.PrimaryChat, Limit: 5})
	if err != nil {
		t.Fatal(err)
	}
	viewer := host.API.(model.ImageSource)
	images := 0
	for _, m := range recent.Items {
		if m.Kind != "image" && m.Kind != "sticker" {
			continue
		}
		if m.Media != nil {
			t.Fatal("shared client received private media data")
		}
		thumb, err := viewer.LoadImage(ctx, m, model.PreviewSize)
		if err != nil || thumb.Size != model.PreviewSize || len(thumb.Bytes) == 0 {
			t.Fatal("missing demo thumbnail", err)
		}
		full, err := viewer.LoadImage(ctx, m, model.FullSize)
		if err != nil || full.Size != model.FullSize || len(full.Bytes) <= len(thumb.Bytes) {
			t.Fatal("missing full-size demo attachment", err)
		}
		images++
	}
	if images != 2 {
		t.Fatal("expected a photo and a sticker in the demo")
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

// Use the full profile lifecycle without enabling the network. The device is
// synthetic and only the outgoing transport and OS keyring are simulated.
func TestLinkedProfileSurvivesRestartAndRevocationErasesIt(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "profile")
	first, err := Open(ctx, Options{Dir: dir, AllowPair: true})
	if err != nil {
		t.Fatal(err)
	}
	defer first.Close()
	container := sqlstore.NewWithDB(first.store.DB(), "sqlite3", nil)
	device := container.NewDevice()
	owner := types.NewJID("12025550199", types.DefaultUserServer)
	owner.Device = 4
	device.ID = &owner
	device.LID = types.NewJID("33775566", types.HiddenUserServer)
	device.Account = &waAdv.ADVSignedDeviceIdentity{
		Details: []byte("test account"), AccountSignature: make([]byte, 64),
		AccountSignatureKey: make([]byte, 32), DeviceSignature: make([]byte, 64),
	}
	if err = device.Save(ctx); err != nil {
		t.Fatal(err)
	}
	online := model.Status{State: "online", Linked: true, Online: true, Synced: true}
	core := first.API.(*service.Service)
	core.Attach(demo.Transport{}, online)
	if err = demo.Seed(ctx, core, time.Now()); err != nil {
		t.Fatal(err)
	}
	display := model.Display{ShowMedia: true, KeepVisible: true}
	if first.Display == nil || first.Display.SaveDisplay(ctx, display) != nil {
		t.Fatal("could not save display settings to the linked profile")
	}
	r := model.SendRequest{ChatID: demo.PrimaryChat, Text: "Mensaje persistente", Key: "restart-1"}
	original, err := core.Send(ctx, r)
	if err != nil || original.Status != "sent" {
		t.Fatal("simulated send failed", err)
	}
	if err = first.Close(); err != nil {
		t.Fatal(err)
	}

	second, err := Open(ctx, Options{Dir: dir})
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	st, err := second.API.Status(ctx)
	if err != nil || !st.Linked || st.Online || st.Demo || st.QR != "" {
		t.Fatal("reopening an existing account should not request a QR", err)
	}
	if err = second.Logout(ctx); !errors.Is(err, model.ErrOffline) {
		t.Fatal("offline logout must not discard the device", err)
	}
	q := model.MessageQuery{ChatID: r.ChatID, Query: "persistente"}
	page, err := second.API.Messages(ctx, q)
	if err != nil || len(page.Items) != 1 || page.Items[0].ID != original.ID {
		t.Fatal("offline history was not restored", err)
	}
	if got, err := second.Display.Display(ctx); err != nil || got != display {
		t.Fatal("reopening the profile lost the display settings", err)
	}
	viewer, ok := second.API.(model.ImageSource)
	if !ok {
		t.Fatal("offline terminal cannot request embedded previews")
	}
	recent, err := second.API.Messages(ctx, model.MessageQuery{ChatID: r.ChatID})
	if err != nil {
		t.Fatal(err)
	}
	var photo, sticker model.Message
	for _, m := range recent.Items {
		if m.Media != nil {
			t.Fatal("regular reads should not include private media data")
		}
		switch m.Kind {
		case "image":
			photo = m
		case "sticker":
			sticker = m
		}
	}
	for _, m := range []model.Message{photo, sticker} {
		if data, err := viewer.LoadImage(ctx, m, model.PreviewSize); err != nil || len(data.Bytes) == 0 {
			t.Fatal("missing encrypted preview after offline restart", err)
		}
		if data, err := viewer.LoadImage(ctx, m, model.FullSize); !errors.Is(err, model.ErrOffline) || len(data.Bytes) != 0 {
			t.Fatal("offline restart should not return a thumbnail as the original", err)
		}
	}
	core = second.API.(*service.Service)
	core.Attach(demo.Transport{}, online)
	retry, err := core.Send(ctx, r)
	if err != nil || retry.ID != original.ID {
		t.Fatal("retry after restart must retain its original receipt", err)
	}

	core.SetStatus(model.Status{State: "logged_out"})
	core.SetStatus(online) // a delayed callback may arrive while closing
	if _, err = second.API.Messages(ctx, q); !errors.Is(err, model.ErrUnlinked) {
		t.Fatal("revocation must immediately prevent reads", err)
	}
	if data, err := viewer.LoadImage(ctx, photo, model.PreviewSize); data.Bytes != nil || !errors.Is(err, model.ErrUnlinked) {
		t.Fatal("revocation must immediately prevent image reads", err)
	}
	if err = second.Close(); err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(dir); err != nil || len(entries) != 0 {
		t.Fatal("revocation left profile files", err)
	}
	if users, err := keyring.ListUsers("WhatsCLI"); err != nil || len(users) != 0 {
		t.Fatal("revocation left a profile key", err)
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

func TestLockForUpdate(t *testing.T) {
	dir, err := privatefs.TempDir()
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	profile := filepath.Join(dir, "demo")
	t.Setenv("WHATSCLI_HOME", profile)
	if p, err := LockForUpdate(""); p != nil || err != nil {
		t.Fatalf("missing profile: %v %v", p, err)
	}
	if _, err := os.Stat(profile); !os.IsNotExist(err) {
		t.Fatal("update created a profile")
	}
	host, err := Open(t.Context(), Options{Dir: dir, Demo: true, Share: true})
	if err != nil {
		t.Fatal(err)
	}
	defer host.Close()
	if _, err = LockForUpdate(profile); !errors.Is(err, vault.ErrBusy) {
		t.Fatalf("session was not detected: %v", err)
	}
	if _, err = host.API.Status(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err = host.Close(); err != nil {
		t.Fatal(err)
	}
	p, err := LockForUpdate("")
	if err != nil || p == nil {
		t.Fatal("could not reserve the profile", err)
	}
	defer p.Close()
	if _, err := LockForUpdate(profile); !errors.Is(err, vault.ErrBusy) {
		t.Fatal("another updater could acquire the profile", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(profile); err != nil || len(files) != 0 {
		t.Fatal("update left files in the profile", files, err)
	}
}
