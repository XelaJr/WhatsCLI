package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type testTTY struct {
	bytes.Buffer
	window tcell.WindowSize
}

func (tty *testTTY) WindowSize() (tcell.WindowSize, error) { return tty.window, nil }

func nativeViewer(t testing.TB) (*app, tcell.SimulationScreen, *fake, *testTTY) {
	t.Helper()
	t.Setenv("NO_COLOR", "")
	a, screen, api := fixture(t, 96, 30)
	tty := &testTTY{window: tcell.WindowSize{Width: 96, Height: 30, PixelWidth: 960, PixelHeight: 600}}
	a.p.graphics = &kittyGraphics{out: tty}
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	tty.Reset()
	return a, screen, api, tty
}

func finishTransfer(t testing.TB, a *app) {
	t.Helper()
	g := a.p.graphics
	for g.upload != nil {
		if err := g.advance(); err != nil {
			t.Fatal(err)
		}
	}
	a.draw()
}

func transmittedImage(t testing.TB, raw []byte) image.Image {
	t.Helper()
	var encoded []byte
	var w, h int
	for _, chunk := range bytes.Split(raw, []byte("\x1b_G")) {
		cmd, _, _ := bytes.Cut(chunk, []byte("\x1b\\"))
		header, data, ok := bytes.Cut(cmd, []byte(";"))
		if !ok || !bytes.Contains(header, []byte(",m=")) {
			continue
		}
		if len(data) > 4096 {
			t.Fatal("oversized Kitty chunk")
		}
		if bytes.HasPrefix(header, []byte("a=t,f=24,")) {
			if _, err := fmt.Sscanf(string(header), "a=t,f=24,s=%d,v=%d,", &w, &h); err != nil {
				t.Fatal(err)
			}
		}
		var err error
		encoded, err = base64.StdEncoding.AppendDecode(encoded, data)
		if err != nil {
			t.Fatal(err)
		}
	}
	if w > 0 && h > 0 {
		if len(encoded) != w*h*3 {
			t.Fatal("invalid RGB24 frame size")
		}
		rgba := image.NewRGBA(image.Rect(0, 0, w, h))
		for i, j := 0, 0; i < len(encoded); i, j = i+3, j+4 {
			copy(rgba.Pix[j:j+3], encoded[i:i+3])
			rgba.Pix[j+3] = 255
		}
		return rgba
	}
	img, err := png.Decode(bytes.NewReader(encoded))
	if err != nil {
		t.Fatal(err)
	}
	return img
}

func TestFullImageFitsAndPansWithoutRetransmission(t *testing.T) {
	a, screen, _, tty := nativeViewer(t)
	typeText(a, "conservar")
	press(a, tcell.KeyF4, tcell.KeyLeft)
	a.draw()
	if job := a.previews.active; job == nil || job.size != model.FullSize || job.message.Kind != "image" {
		t.Fatal("enlargement did not request the selected photo")
	}
	finishPreviews(t, a)
	g := a.p.graphics
	if g.upload == nil || !strings.Contains(painted(screen), "Cargando imagen") {
		t.Fatal("large transmission should yield to the input loop")
	}
	finishTransfer(t, a)
	if len(g.last) != 1 || g.last[0].cols != 75 || g.last[0].rows != 25 || !strings.Contains(painted(screen), "1536 × 1024 · Ajustada") {
		t.Fatalf("bad fit: %v\n%s", g.last, painted(screen))
	}
	// Inspect the actual Kitty byte stream, independently of the size label.
	full := transmittedImage(t, tty.Bytes())
	if size := full.Bounds().Size(); size != image.Pt(1536, 1024) {
		t.Fatalf("enlarged the thumbnail instead of the full photo: %v", size)
	}
	tty.Reset()
	typeText(a, "1")
	a.draw()
	place := g.last[0]
	if !a.history.detail.actual || place.crop != image.Rect(298, 262, 1238, 762) ||
		place.cols != 0 || place.rows != 0 || !strings.Contains(painted(screen), "100 %") {
		t.Fatalf("wrong 1:1 crop: %+v", place)
	}
	press(a, tcell.KeyRight, tcell.KeyDown)
	a.draw()
	if crop := g.last[0].crop; crop.Min.X <= place.crop.Min.X || crop.Min.Y <= place.crop.Min.Y {
		t.Fatal("arrows did not move the full-resolution image")
	}
	for range 20 {
		press(a, tcell.KeyRight)
		a.event(tcell.NewEventMouse(2, 4, tcell.WheelDown, tcell.ModNone))
	}
	a.draw()
	if g.last[0].crop.Max != full.Bounds().Max {
		t.Fatal("pan did not clamp at the far corner")
	}
	typeText(a, "0")
	a.draw()
	if g.last[0].cols != 75 || a.history.detail.actual || bytes.Contains(tty.Bytes(), []byte("a=t,")) {
		t.Fatal("reset should only replace the placement")
	}
	id := g.last[0].id
	tty.Reset()
	screen.SetSize(76, 25)
	tty.window = tcell.WindowSize{Width: 76, Height: 25, PixelWidth: 760, PixelHeight: 500}
	a.event(tcell.NewEventResize(76, 25))
	a.draw()
	if g.upload != nil || g.last[0].id != id || g.last[0].cols != 60 || g.last[0].rows != 20 ||
		!bytes.Contains(tty.Bytes(), []byte("a=p,")) || bytes.Contains(tty.Bytes(), []byte("a=d,")) {
		t.Fatal("resize should reframe the existing image without a transfer")
	}
	press(a, tcell.KeyEsc)
	a.draw()
	if a.history.detail.full != nil || a.draft().value != "conservar" || !bytes.Contains(tty.Bytes(), []byte("a=d,d=I")) {
		t.Fatal("closing the viewer retained the full image or modified the draft")
	}
}

func TestKittyLocalAndRemotePhotoPixels(t *testing.T) {
	photo := image.NewYCbCr(image.Rect(0, 0, 251, 127), image.YCbCrSubsampleRatio420)
	for i := range photo.Y {
		photo.Y[i] = uint8(i)
	}
	for i := range photo.Cb {
		photo.Cb[i], photo.Cr[i] = uint8(i/2), uint8(i/3)
	}
	for _, ssh := range []string{"", "remote"} {
		t.Setenv("SSH_TTY", "")
		t.Setenv("SSH_CONNECTION", ssh)
		src := encodeTerminalImage(t.Context(), photo)
		if src.rgb != (ssh == "") {
			t.Fatal("expected RGB locally and PNG over SSH")
		}
		var out bytes.Buffer
		tx := transmission{id: 1, terminalImage: src}
		if err := tx.write(&out, len(src.data)); err != nil {
			t.Fatal(err)
		}
		got := transmittedImage(t, out.Bytes())
		for i := range photo.Y {
			x, y := i%photo.Rect.Dx(), i/photo.Rect.Dx()
			want := color.RGBAModel.Convert(photo.At(x, y))
			if got.At(x, y) != want {
				t.Fatalf("pixel (%d,%d) changed in transit: got %v, want %v", x, y, got.At(x, y), want)
			}
		}
	}
}

func TestKittyPreservesTranslucentStickerEdges(t *testing.T) {
	src := image.NewNYCbCrA(image.Rect(0, 0, 5, 5), image.YCbCrSubsampleRatio420)
	src.Y[12], src.A[12] = 100, 7
	src.Cb[4], src.Cr[4] = 125, 140
	sticker := src.SubImage(image.Rect(2, 2, 4, 4))
	img := encodeTerminalImage(t.Context(), sticker)
	got, err := png.Decode(bytes.NewReader(img.data))
	if err != nil {
		t.Fatal(err)
	}
	r, g, b := color.YCbCrToRGB(100, 125, 140)
	if got.At(0, 0) != (color.NRGBA{R: r, G: g, B: b, A: 7}) {
		t.Fatal("a translucent edge lost its original color or alpha", got.At(0, 0))
	}
}

func TestKittyPositionUsesPhysicalCells(t *testing.T) {
	var d imageDetail
	src := &terminalImage{size: image.Pt(503, 401)}
	d.full = src
	pos := d.position(src, image.Pt(9, 17), image.Pt(90, 30))
	if pos.cols != 0 || pos.rows != 0 || pos.inset != image.Pt(0, 3) ||
		pos.x != 18 || pos.y != 5 || pos.crop.Size() != src.size {
		t.Fatalf("small image should be shown at 100%% with margins: %+v", pos)
	}
	pos = d.position(src, image.Pt(10, 20), image.Pt(30, 20))
	if pos.cols != 30 || pos.rows != 12 {
		t.Fatal("incorrect fit after resize", pos)
	}
	d.setActual(true)
	d.pan(20, 20)
	pos = d.position(src, image.Pt(10, 20), image.Pt(40, 30))
	if !pos.crop.In(image.Rectangle{Max: src.size}) || pos.crop.Size() != image.Pt(400, 401) {
		t.Fatal("crop escaped the image after resize", pos)
	}
	pos = d.position(src, image.Point{}, image.Pt(60, 30))
	if d.actual || pos.cols != 60 || pos.rows != 30 {
		t.Fatal("cannot assume a pixel size when a TTY does not report one")
	}
}

func TestInterruptFullImageUpload(t *testing.T) {
	// Use a small synthetic transfer buffer to test all cancellation paths
	// independently of compression speed.
	for _, action := range []string{"escape", "hide", "disable", "blur", "change", "lock", "delete", "expire", "logout"} {
		t.Run(action, func(t *testing.T) {
			a, screen, _, tty := nativeViewer(t)
			press(a, tcell.KeyF4)
			h := &a.history
			id := h.zoom
			h.detail.full = &terminalImage{size: image.Pt(900, 600), data: make([]byte, 2*burstBytes)}
			a.draw()
			g := a.p.graphics
			if g.upload == nil || g.advance() != nil || g.upload == nil {
				t.Fatal("expected an unfinished transfer")
			}
			tty.Reset()
			switch action {
			case "escape":
				press(a, tcell.KeyEsc)
			case "hide":
				press(a, tcell.KeyCtrlP)
			case "disable":
				press(a, tcell.KeyF2)
			case "blur":
				a.event(tcell.NewEventFocus(false))
			case "change":
				press(a, tcell.KeyRight)
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "delete", "expire":
				page := slices.Clone(h.items)
				for i := range page {
					if page[i].ID == id {
						if action == "delete" {
							page[i].Kind, page[i].Text = "deleted", ""
						} else {
							page[i].ExpiresAt = time.Now().Unix() - 1
						}
					}
				}
				h.set(model.Messages{Items: page})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			}
			a.draw()
			if g.upload != nil || h.detail.full != nil || !bytes.HasPrefix(tty.Bytes(), []byte("\x1b_Ga=d,d=I")) {
				t.Fatal("partial native image remained visible")
			}
			if action == "blur" && (len(g.last) != 0 || strings.TrimSpace(painted(screen)) != "") {
				t.Fatal("lost focus did not leave the terminal blank")
			}
		})
	}
}

func TestFullImageFallbackAndRetry(t *testing.T) {
	a, screen, api, _ := nativeViewer(t)
	a.previews.source = imageSourceFunc(func(context.Context, model.Message, model.ImageSize) (model.ImageData, error) {
		return model.ImageData{}, model.ErrOffline
	})
	press(a, tcell.KeyF4)
	a.draw()
	finishPreviews(t, a)
	if !errors.Is(a.history.detail.err, model.ErrOffline) || !strings.Contains(painted(screen), "Miniatura · Sin conexión") {
		t.Fatal("offline thumbnail was mislabeled as full resolution")
	}
	a.previews.source = api
	press(a, tcell.KeyCtrlL)
	refresh(t, a)
	finishPreviews(t, a)
	finishTransfer(t, a)
	if a.history.detail.full == nil || a.history.detail.err != nil {
		t.Fatal("retry did not replace the thumbnail")
	}
}

func TestLateFullImageCannotReopenViewer(t *testing.T) {
	for _, action := range []string{"close", "change", "disable", "blur", "hide"} {
		t.Run(action, func(t *testing.T) {
			a, _, _, tty := nativeViewer(t)
			started := make(chan struct{})
			a.previews.source = imageSourceFunc(func(ctx context.Context, _ model.Message, _ model.ImageSize) (model.ImageData, error) {
				close(started)
				<-ctx.Done()
				return model.ImageData{}, ctx.Err()
			})
			press(a, tcell.KeyF4)
			a.draw()
			take(t, started)
			switch action {
			case "close":
				press(a, tcell.KeyEsc)
			case "change":
				press(a, tcell.KeyPgDn)
			case "disable":
				press(a, tcell.KeyF2)
			case "blur":
				a.event(tcell.NewEventFocus(false))
			case "hide":
				press(a, tcell.KeyCtrlP)
			}
			a.draw()
			result := take(t, a.previews.done)
			if !errors.Is(result.err, context.Canceled) {
				t.Fatal("loading the full image was not cancelled")
			}
			// A successful decode could already have been queued when the
			// keystroke arrived. It must not reach the next frame.
			result.err = nil
			result.native = &terminalImage{size: image.Pt(900, 600), data: []byte("late")}
			tty.Reset()
			a.previewReady(result)
			a.previews.source = nil
			a.draw()
			if a.history.detail.full != nil || bytes.Contains(tty.Bytes(), []byte("a=t,")) {
				t.Fatal("accepted a stale full-size result")
			}
		})
	}
}

func TestViewerLosesAccessBeforeChatRefresh(t *testing.T) {
	for _, failure := range []error{model.ErrUnlinked, model.ErrLocked, model.ErrForbidden} {
		t.Run(failure.Error(), func(t *testing.T) {
			a, screen, _, _ := nativeViewer(t)
			old := snapshot{generation: a.generation, status: a.status, fields: messages,
				query: a.messageQuery(), page: model.Messages{Items: a.history.items}}
			a.previews.source = imageSourceFunc(func(context.Context, model.Message, model.ImageSize) (model.ImageData, error) {
				return model.ImageData{}, failure
			})
			press(a, tcell.KeyF4)
			a.draw()
			finishPreviews(t, a)
			a.apply(old)
			a.draw()
			if a.selected.ID != "" || len(a.p.graphics.last) != 0 || strings.Contains(painted(screen), "faro") {
				t.Fatal("viewer fell back to a thumbnail after a revocation")
			}
		})
	}
}

func TestViewerReusesDownloadedSticker(t *testing.T) {
	a, _, api, tty := nativeViewer(t)
	press(a, tcell.KeyF2)
	a.draw()
	// A sticker without a thumbnail needs one download even for the
	// conversation. Reopening it should not need the network.
	var requests []model.ImageSize
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if m.Kind == "sticker" {
			requests = append(requests, size)
			return api.LoadImage(ctx, m, model.FullSize)
		}
		return api.LoadImage(ctx, m, size)
	})
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	sticker := a.history.shown[1].id
	if len(a.history.previews[sticker].file) == 0 {
		t.Fatal("sticker bytes were not retained")
	}
	tty.Reset()
	press(a, tcell.KeyF4)
	a.draw()
	if a.history.zoom != sticker {
		t.Fatal("F4 skipped the most recent image")
	}
	finishPreviews(t, a)
	finishTransfer(t, a)
	if !slices.Equal(requests, []model.ImageSize{model.PreviewSize}) {
		t.Fatalf("unexpected sticker downloads: %v", requests)
	}
	full := transmittedImage(t, tty.Bytes())
	if full.Bounds().Size() != image.Pt(1263, 1245) {
		t.Fatal("did not open the full-size sticker")
	}
	if _, _, _, alpha := full.At(0, 0).RGBA(); alpha != 0 {
		t.Fatal("lost sticker transparency")
	}
	press(a, tcell.KeyF2)
	a.draw()
	if a.history.detail.full != nil || a.history.previews != nil || len(a.p.graphics.last) != 0 {
		t.Fatal("cached sticker remained after turning off previews")
	}
}
