package tui

import (
	"bytes"
	"context"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type imageDestination struct {
	delayedClipboard
	png      []byte
	writeErr error
}

func (d *imageDestination) WriteImage(ctx context.Context, data []byte) error {
	if d.writeErr != nil {
		return d.writeErr
	}
	d.png = data
	return ctx.Err()
}

func finishImageWrite(t testing.TB, a *app) {
	t.Helper()
	deadline := time.After(15 * time.Second) // full-size PNG encoding under -race
	for n := 0; a.clip.written != nil; n++ {
		if n == 2 {
			t.Fatal("copy restarted")
		}
		select {
		case result := <-a.clip.written:
			a.copied(result)
		case <-deadline:
			t.Fatal("image copy timed out")
		}
	}
	if a.clip.copyTarget != nil || a.clip.stopCopy != nil {
		t.Fatal("retained image operation")
	}
}

func TestCopyViewerUsesOriginalPixels(t *testing.T) {
	a, screen, f := fixture(t, 96, 30)
	dest := &imageDestination{}
	a.clip.desktop = dest
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4)
	a.notice = ""
	a.draw()
	finishPreviews(t, a)
	if !strings.Contains(painted(screen), "^C Copiar") {
		t.Fatal("missing viewer copy shortcut")
	}
	a.previews.source = imageSourceFunc(func(context.Context, model.Message, model.ImageSize) (model.ImageData, error) {
		t.Error("redownloaded an open image")
		return model.ImageData{}, model.ErrNotFound
	})
	typeText(a, "1")
	press(a, tcell.KeyRight)
	if a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, tcell.ModCtrl)) {
		t.Fatal("copy quit the viewer")
	}
	finishImageWrite(t, a)
	img, err := png.Decode(bytes.NewReader(dest.png))
	if err != nil || img.Bounds().Size() != image.Pt(1263, 1245) {
		t.Fatal("expected original sticker dimensions", err)
	}
	if _, _, _, alpha := img.At(0, 0).RGBA(); alpha != 0 {
		t.Fatal("lost sticker transparency")
	}
	a.draw()
	if a.history.zoom == "" || !strings.Contains(painted(screen), "Imagen copiada") ||
		len(screen.GetClipboardData()) != 0 || len(f.requests) != 0 {
		t.Fatal("viewer copy closed, sent data over OSC or failed to acknowledge the copy")
	}
}

func TestCopyImageFromReplyOrTextRange(t *testing.T) {
	a, s, _ := fixture(t, 88, 30)
	dest := &imageDestination{}
	a.clip.desktop, a.opts.ReadOnly = dest, true
	press(a, tcell.KeyEnter, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyUp, tcell.KeyUp)
	id := a.history.reply
	asset := animatedSticker(t)
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if size != model.FullSize || m.ID != id || m.Kind != "image" {
			t.Error("wrong attachment requested")
		}
		return model.ImageData{Bytes: asset, Size: size}, ctx.Err()
	})
	modified(a, tcell.ModCtrl, tcell.KeyInsert)
	if !strings.Contains(a.notice, "Descargando") {
		t.Fatal("no progress feedback")
	}
	finishImageWrite(t, a)
	pic, err := png.Decode(bytes.NewReader(dest.png))
	if err != nil || pic.Bounds().Size() != image.Pt(98, 95) || len(s.GetClipboardData()) > 0 {
		t.Fatal("did not copy the full first frame", err)
	}
	a.clip.desktop = nil
	for i, m := range a.history.items {
		if m.ID == id {
			a.history.selection = textRange{textPoint{i, 1}, textPoint{i, 5}}
		}
	}
	press(a, tcell.KeyCtrlC)
	if string(s.GetClipboardData()) != "Foto" || a.clip.written != nil {
		t.Fatal("copied the image instead of the selected caption")
	}
}

func TestImageCopyRevalidatesBeforeExport(t *testing.T) {
	for _, action := range []string{"blur", "hide", "disable", "switch", "delete", "expire", "lock", "logout"} {
		t.Run(action, func(t *testing.T) {
			a, s, _ := fixture(t, 80, 26)
			dest := &imageDestination{}
			a.clip.desktop = dest
			press(a, tcell.KeyEnter, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyUp)
			asset := demoSticker(t)
			a.previews.source = imageSourceFunc(func(ctx context.Context, _ model.Message, size model.ImageSize) (model.ImageData, error) {
				return model.ImageData{Bytes: asset, Size: size}, ctx.Err()
			})
			press(a, tcell.KeyCtrlC)
			ready := take(t, a.clip.written)
			if ready.err != nil || len(ready.png) == 0 || len(dest.png) != 0 {
				t.Fatal("image not staged for validation")
			}
			switch action {
			case "blur":
				a.display.KeepVisible = true
				a.event(tcell.NewEventFocus(false))
			case "hide":
				press(a, tcell.KeyCtrlP)
			case "disable":
				press(a, tcell.KeyF2)
			case "switch":
				press(a, tcell.KeyTab, tcell.KeyDown)
			case "delete":
				a.history.set(model.Messages{})
			case "expire":
				a.history.items[len(a.history.items)-2].ExpiresAt = time.Now().Unix()
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			}
			a.copied(ready)
			finishImageWrite(t, a)
			if len(dest.png)+len(s.GetClipboardData())+len(a.localImage) != 0 {
				t.Fatal("copied an unavailable image")
			}
		})
	}
}

type revokedImageSource struct{ model.ImageSource }

func (revokedImageSource) CheckImage(context.Context, model.Message) error {
	return model.ErrLocked
}

func TestCopyChecksCachedImageAgainstIndex(t *testing.T) {
	a, _, _ := fixture(t, 96, 30)
	press(a, tcell.KeyEnter, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyUp)
	a.previews.source = revokedImageSource{}
	a.history.previews = map[string]*preview{
		a.history.reply: {file: demoSticker(t), message: a.history.items[len(a.history.items)-2]},
	}
	press(a, tcell.KeyCtrlC)
	finishImageWrite(t, a)
	if a.localImage != nil || a.selected.ID != "" {
		t.Fatal("the index revoked the attachment but it was still accessible")
	}
}

func TestDisablingImagesCancelsCopyInProgress(t *testing.T) {
	a, _, _ := fixture(t, 96, 30)
	press(a, tcell.KeyEnter, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyUp)
	started := make(chan struct{})
	a.previews.source = imageSourceFunc(func(ctx context.Context, _ model.Message, _ model.ImageSize) (model.ImageData, error) {
		close(started)
		<-ctx.Done()
		return model.ImageData{}, ctx.Err()
	})
	press(a, tcell.KeyCtrlC)
	take(t, started)
	press(a, tcell.KeyF2)
	a.draw()
	if a.clip.copyTarget != nil {
		t.Fatal("attachment download still active after F2")
	}
	a.copied(take(t, a.clip.written))
	if a.localImage != nil || a.clip.written != nil {
		t.Fatal("cancelled copy left a pending result")
	}
}

func TestImageCopyWithoutDesktopNeverUsesOSC(t *testing.T) {
	for _, backend := range []string{"remote", "unavailable", "failed"} {
		t.Run(backend, func(t *testing.T) {
			a, screen, _ := fixture(t, 96, 30)
			if backend != "remote" {
				dest := &imageDestination{writeErr: clipboard.ErrUnavailable}
				if backend == "failed" {
					dest.writeErr = clipboard.ErrTooLarge
				}
				a.clip.desktop = dest
			}
			press(a, tcell.KeyEnter, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyUp)
			asset := demoSticker(t)
			a.history.previews = map[string]*preview{
				a.history.reply: {file: asset, message: a.history.items[len(a.history.items)-2]},
			}
			press(a, tcell.KeyCtrlC, tcell.KeyEsc, tcell.KeyCtrlV)
			finishImageWrite(t, a)
			if len(screen.GetClipboardData()) != 0 || a.clip.target != nil || a.clip.read != nil || a.clip.timeout != nil {
				t.Fatal("image copy exported data via OSC or pasted stale text")
			}
			if backend == "failed" {
				if a.localImage != nil || !strings.Contains(a.notice, "grande") {
					t.Fatal("incorrectly reported write success")
				}
				return
			}
			if !bytes.HasPrefix(a.localImage, pngSignature) || !strings.Contains(a.notice, "F5") {
				t.Fatal("no local fallback")
			}
			press(a, tcell.KeyF5)
			if result := take(t, a.clip.read); !result.imagePaste || result.err != nil || result.photo == nil {
				t.Fatal("local fallback not usable", result.err)
			}
			a.clip.stopRead()
			press(a, tcell.KeyF2)
			if a.localImage != nil {
				t.Fatal("retained fallback after hiding images")
			}
		})
	}
}

func TestClipboardPNGFromKittyPixels(t *testing.T) {
	for _, pic := range []*terminalImage{
		{size: image.Pt(1, 1), rgb: true, data: []byte{123, 45, 67}},
		{size: image.Pt(1, 1), rgba: true, data: []byte{123, 45, 67, 128}},
	} {
		got, err := png.Decode(bytes.NewReader(clipboardPNG(t.Context(), pic)))
		if err != nil {
			t.Fatal(err)
		}
		want := color.NRGBA{123, 45, 67, 255}
		if pic.rgba {
			want.A = 128
		}
		if color.NRGBAModel.Convert(got.At(0, 0)) != want {
			t.Fatal("altered packed Kitty pixels")
		}
	}
}
