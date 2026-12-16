package demo

import (
	"bytes"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/store"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

func TestDemoPhotoRoundTripAndRevocation(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(testutil.PrivateDir(t), "demo.db"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	core := service.New(st)
	core.Attach(Transport{}, Status())
	if err := Seed(ctx, core, time.Now()); err != nil {
		t.Fatal(err)
	}
	m, err := core.SendImage(ctx, model.SendRequest{ChatID: PrimaryChat}, fullLighthouse)
	if err != nil || m.Kind != "image" || m.Text != "[Imagen]" || m.Media != nil || m.Status != "sent" {
		t.Fatal("demo send", err, m)
	}
	preview, err := core.LoadImage(ctx, m, model.PreviewSize)
	if err != nil || preview.Size != model.PreviewSize || !preview.CanDownload || len(preview.Bytes) == 0 || len(preview.Bytes) > model.MaxThumbnailBytes {
		t.Fatal("demo preview", err)
	}
	full, err := core.LoadImage(ctx, m, model.FullSize)
	if err != nil || !bytes.Equal(full.Bytes, fullLighthouse) {
		t.Fatal("demo full-size", err)
	}
	if err := core.CheckImage(ctx, m); err != nil {
		t.Fatal(err)
	}
	if err := core.Apply(ctx, model.Batch{Locked: map[string]bool{PrimaryChat: true}}); err != nil {
		t.Fatal(err)
	}
	if err := core.CheckImage(ctx, m); !errors.Is(err, model.ErrLocked) {
		t.Fatal("stale viewer image accepted", err)
	}
	if _, err := core.LoadImage(ctx, m, model.FullSize); !errors.Is(err, model.ErrNotFound) {
		t.Fatal("photo survived lock", err)
	}
}
