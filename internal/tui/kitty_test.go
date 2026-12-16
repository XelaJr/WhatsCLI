package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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
	a.p.graphics = &terminalGraphics{out: tty}
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	tty.Reset()
	return a, screen, api, tty
}

func finishTransfer(t testing.TB, a *app) {
	t.Helper()
	g := a.p.graphics
	for {
		for g.upload != nil {
			if err := g.advance(); err != nil {
				t.Fatal(err)
			}
		}
		a.draw()
		if g.upload == nil {
			return
		}
	}
}

// A very small thumbnail and a portrait with detail absent from that
// thumbnail. A larger copy of the same pixels would fail the color check.
func tinyPortrait(t testing.TB) (*app, *testTTY, model.Message) {
	t.Helper()
	a, _, _ := fixture(t, 203, 45)
	tty := &testTTY{window: tcell.WindowSize{Width: 203, Height: 45, PixelWidth: 1827, PixelHeight: 900}}
	a.p.graphics = &terminalGraphics{out: tty}
	thumb := image.NewRGBA(image.Rect(0, 0, 24, 36))
	draw.Draw(thumb, thumb.Bounds(), image.Black, image.Point{}, draw.Src)
	full := image.NewRGBA(image.Rect(0, 0, 480, 720))
	draw.Draw(full, full.Bounds(), image.Black, image.Point{}, draw.Src)
	draw.Draw(full, image.Rect(240, 0, 480, 720), image.White, image.Point{}, draw.Src)
	m := a.history.items[len(a.history.items)-3]
	m.Media = &model.Media{
		Thumbnail: encodeTerminalImage(t.Context(), thumb).data,
		Download:  encodeTerminalImage(t.Context(), full).data,
	}
	a.history.set(model.Messages{Items: []model.Message{m}})
	press(a, tcell.KeyEnter, tcell.KeyF2)
	return a, tty, m
}

func TestKittySharpensVisiblePhotoAndReusesFile(t *testing.T) {
	for _, enlarge := range []string{"before", "during", "after"} {
		t.Run(enlarge, func(t *testing.T) {
			a, tty, m := tinyPortrait(t)
			if enlarge == "before" {
				a.status.Synced = false // local thumbnail is available before the network
			}
			var calls []model.ImageSize
			a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
				calls = append(calls, size)
				if size == model.PreviewSize {
					return model.ImageData{Bytes: m.Media.Thumbnail, CanDownload: true}, nil
				}
				return model.ImageData{Bytes: m.Media.Download, Size: size}, nil
			})
			a.draw()
			a.previewReady(take(t, a.previews.done))
			a.draw()
			h := &a.history
			if len(h.shown) != 1 || transmittedImage(t, tty.Bytes()).Bounds().Size() != image.Pt(24, 36) {
				t.Fatal("expected the embedded thumbnail first")
			}
			area := h.shown[0]
			upgrading := a.previews.active != nil && a.previews.active.upgrade
			if area.Size() != image.Pt(18, 12) || upgrading != (enlarge != "before") {
				t.Fatalf("wrong portrait size or missing automatic download: %v", area.Size())
			}
			tty.Reset()
			if enlarge != "after" {
				a.status.Synced = true
				press(a, tcell.KeyF4)
				a.draw()
			}
			finishPreviews(t, a)
			finishTransfer(t, a)
			if enlarge == "after" {
				photo := transmittedImage(t, tty.Bytes())
				r, _, _, _ := photo.At(130, 80).RGBA()
				if photo.Bounds().Size() != image.Pt(160, 240) || r != 65535 || h.shown[0] != area {
					t.Fatal("the sharper pixels should replace the thumbnail without moving the chat", photo.Bounds())
				}
				press(a, tcell.KeyF4)
				a.draw()
				finishPreviews(t, a)
				finishTransfer(t, a)
			}
			if h.detail.full == nil || h.detail.full.size != image.Pt(480, 720) ||
				!slices.Equal(calls, []model.ImageSize{model.PreviewSize, model.FullSize}) {
				t.Fatal("F4 did not reuse the visible photo's download", calls)
			}
			press(a, tcell.KeyEsc)
			a.draw()
			finishPreviews(t, a)
			if h.previews[m.ID].native.size != image.Pt(160, 240) || len(calls) != 2 {
				t.Fatal("closing the viewer lost or re-downloaded the sharpened image")
			}
		})
	}
}

func TestKittySkipsUnnecessaryDownloads(t *testing.T) {
	a, _, m := tinyPortrait(t)
	large := m
	large.ID += "-large"
	a.history.set(model.Messages{Items: []model.Message{m, large}})
	var mu sync.Mutex
	var downloads []string
	a.previews.source = imageSourceFunc(func(ctx context.Context, msg model.Message, size model.ImageSize) (model.ImageData, error) {
		if size == model.FullSize {
			mu.Lock()
			downloads = append(downloads, msg.ID)
			mu.Unlock()
			return model.ImageData{}, model.ErrNotFound
		}
		if msg.ID == large.ID {
			return model.ImageData{Bytes: m.Media.Download, CanDownload: true}, nil
		}
		return model.ImageData{Bytes: m.Media.Thumbnail}, nil
	})
	a.draw()
	finishPreviews(t, a)
	if len(a.history.shown) != 2 || len(downloads) != 0 {
		t.Fatal("a sufficiently detailed preview or one with no reference triggered a download", downloads)
	}
}

func TestKittyKeepsThumbnailOnFailedUpgrade(t *testing.T) {
	a, _, m := tinyPortrait(t)
	a.status.Online, a.status.Synced = false, false
	requests := 0
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if size == model.PreviewSize {
			return model.ImageData{Bytes: m.Media.Thumbnail, CanDownload: true}, nil
		}
		requests++
		return model.ImageData{}, model.ErrNotFound
	})
	a.draw()
	finishPreviews(t, a)
	if requests != 0 || len(a.history.shown) != 1 {
		t.Fatal("offline should only display the embedded image")
	}
	a.status.Online, a.status.Synced = true, true
	for range 3 {
		a.draw()
		finishPreviews(t, a)
	}
	entry := a.history.previews[m.ID]
	if requests != 1 || !entry.ready() || entry.native.size != image.Pt(24, 36) || entry.err != nil {
		t.Fatal("failed upgrade lost a thumbnail or repeated network work")
	}
}

func TestKittyCancelsOffscreenUpgrade(t *testing.T) {
	a, tty, m := tinyPortrait(t)
	filler := model.Message{ID: "older", ChatID: m.ChatID, Timestamp: m.Timestamp - 1, Kind: "text", Text: strings.Repeat("línea\n", 60)}
	a.history.set(model.Messages{Items: []model.Message{filler, m}})
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if size == model.PreviewSize {
			return model.ImageData{Bytes: m.Media.Thumbnail, CanDownload: true}, nil
		}
		<-ctx.Done()
		return model.ImageData{}, ctx.Err()
	})
	a.draw()
	a.previewReady(take(t, a.previews.done))
	a.draw()
	if a.previews.active == nil || !a.previews.active.upgrade {
		t.Fatal("expected a pending improvement")
	}
	// Scroll until even the first line of the picture is below the screen.
	a.scroll(a.layout.bodyRows + 2 - a.history.shown[0].Min.Y)
	a.draw()
	r := take(t, a.previews.done)
	if !errors.Is(r.err, context.Canceled) {
		t.Fatal("offscreen request was not cancelled")
	}
	tty.Reset()
	r.err, r.native, r.file = nil, &terminalImage{size: image.Pt(160, 240)}, m.Media.Download
	a.previewReady(r)
	a.draw()
	entry := a.history.previews[m.ID]
	if len(entry.file) != 0 || entry.native == r.native || tty.Len() != 0 || a.previews.busy {
		t.Fatal("a late offscreen upgrade reached the cache or the terminal")
	}
}

func TestKittyInlineTransfersFollowVisibleRows(t *testing.T) {
	var out bytes.Buffer
	g := &terminalGraphics{out: &out}
	picture := func(n int) *terminalImage {
		return &terminalImage{size: image.Pt(100, 200), data: make([]byte, n)}
	}
	first, second, third := picture(5), picture(2*burstBytes), picture(2*burstBytes)
	show := func() {
		g.removeHidden(false)
		g.show()
	}
	g.row(first, 1, 2, 10, 10, 9)
	g.row(second, 1, 3, 10, 10, 0)
	g.row(third, 1, 4, 10, 10, 0)
	show()
	if g.upload == nil || g.upload.terminalImage != second || g.last[2].id != 0 || g.advance() != nil {
		t.Fatal("expected a single active inline transmission")
	}
	id := g.upload.id
	g.row(second, 1, 2, 10, 10, 4)
	g.row(third, 1, 3, 10, 10, 0)
	show()
	if g.upload == nil || g.upload.id != id || g.advance() != nil || g.upload != nil {
		t.Fatal("removing the first picture interrupted the second")
	}
	if !strings.Contains(out.String(), fmt.Sprintf("a=p,i=%d,p=1,q=2,C=1,x=0,y=80,w=100,h=20", id)) {
		t.Fatal("the completed upload used a stale crop")
	}
	g.row(second, 1, 2, 10, 10, 4)
	g.row(third, 1, 3, 10, 10, 0)
	show()
	if g.upload == nil || g.upload.terminalImage != third {
		t.Fatal("the next visible picture did not start")
	}
	out.Reset()
	show()
	if g.upload != nil || len(g.last) > 0 || strings.Count(out.String(), "a=d,d=I") != 2 {
		t.Fatal("a partial image remained after the privacy screen")
	}
}

func transmittedImage(t testing.TB, raw []byte) image.Image {
	t.Helper()
	var encoded []byte
	var w, h, bpp int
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
			bpp = 3
		} else if bytes.HasPrefix(header, []byte("a=t,f=32,")) {
			if _, err := fmt.Sscanf(string(header), "a=t,f=32,s=%d,v=%d,", &w, &h); err != nil {
				t.Fatal(err)
			}
			bpp = 4
		}
		var err error
		encoded, err = base64.StdEncoding.AppendDecode(encoded, data)
		if err != nil {
			t.Fatal(err)
		}
	}
	if w > 0 && h > 0 {
		if len(encoded) != w*h*bpp {
			t.Fatal("invalid raw frame size")
		}
		if bpp == 4 {
			return &image.NRGBA{Pix: encoded, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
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
			interrupted := g.upload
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
			// A different image may itself need a multi-part transfer.
			deletion := fmt.Sprintf("\x1b_Ga=d,d=I,i=%d,", interrupted.id)
			if g.upload == interrupted || h.detail.full != nil || !bytes.HasPrefix(tty.Bytes(), []byte(deletion)) {
				t.Fatal("partial native image remained visible")
			}
			if g.upload != nil && (len(g.last) == 0 || g.upload.terminalImage == interrupted.terminalImage) {
				t.Fatal("an aborted image was queued again")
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

func TestKittyGPUCacheReusesPixelsAcrossScrollAndF4AndPurgesOnPrivacy(t *testing.T) {
	a, _, _, tty := nativeViewer(t)
	finishTransfer(t, a)
	tty.Reset()
	// Return from F4 should reuse the inline thumbnails cached in Kitty GPU memory
	// (a=d,d=i on hide, a=p on restore, zero a=t retransmission), while still
	// freeing the full-res viewer image with a=d,d=I.
	press(a, tcell.KeyF4)
	a.draw()
	finishPreviews(t, a)
	finishTransfer(t, a)
	tty.Reset()

	press(a, tcell.KeyEsc)
	a.draw()
	out := tty.String()
	if !strings.Contains(out, "a=d,d=I") {
		t.Fatal("closing F4 did not free full-resolution image data")
	}
	if strings.Contains(out, "a=t,") {
		t.Fatalf("closing F4 retransmitted cached inline thumbnails: %q", out)
	}
	if strings.Count(out, "a=p,") < 2 {
		t.Fatalf("closing F4 did not re-place cached inline thumbnails: %q", out)
	}

	// Scroll both images off-screen and back: zero pixel retransmission.
	tty.Reset()
	a.scroll(20)
	a.draw()
	if strings.Contains(tty.String(), "a=t,") {
		t.Fatal("scrolling off-screen transmitted image data")
	}
	tty.Reset()
	a.newest()
	a.draw()
	if strings.Contains(tty.String(), "a=t,") {
		t.Fatalf("scrolling back retransmitted cached inline thumbnails: %q", tty.String())
	}

	// Privacy blur must free all placements AND resident GPU cache entries with d=I.
	tty.Reset()
	a.event(tcell.NewEventFocus(false))
	a.draw()
	if strings.Count(tty.String(), "a=d,d=I") < 2 || len(a.p.graphics.resident) != 0 {
		t.Fatalf("privacy blur left GPU-cached images resident: %q (resident=%d)", tty.String(), len(a.p.graphics.resident))
	}
}

func TestEmptyHistoryPurgesCachedThumbnails(t *testing.T) {
	a, _, _, tty := nativeViewer(t)
	finishTransfer(t, a)
	a.saveHistoryPreviews()
	tty.Reset()
	a.history.set(model.Messages{})
	a.draw()
	if len(a.previewCache.entries) != 0 || len(a.p.graphics.resident) != 0 || !strings.Contains(tty.String(), "a=d,d=I") {
		t.Fatal("empty history left a cached image in the app or the terminal")
	}
}

func TestSessionCacheOnlyKeepsNonExpiringThumbnails(t *testing.T) {
	a, _, _ := fixture(t, 96, 30)
	a.display.ShowMedia = true
	thumb := &terminalImage{size: image.Pt(2, 2)}
	a.history.previews = map[string]*preview{
		"normal": {message: model.Message{ID: "normal"}, native: thumb, file: []byte("attachment")},
		"timed":  {message: model.Message{ID: "timed", ExpiresAt: time.Now().Unix() + 60}, native: thumb},
	}
	a.saveHistoryPreviews()
	entry := a.previewCache.entries[mediaKey{id: "normal"}]
	if len(a.previewCache.entries) != 1 || entry == nil || entry.entry.native != thumb || entry.entry.file != nil {
		t.Fatal("only the permanent thumbnail should be available on a future visit")
	}
}

func TestSessionPreviewCacheInstantChatSwitchAndPrivacyWipe(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, _, api := fixture(t, 110, 36)
	var calls atomic.Int32
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		calls.Add(1)
		return api.LoadImage(ctx, m, size)
	})
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if calls.Load() != 2 || len(a.history.shown) != 2 {
		t.Fatalf("expected 2 initial loads, got calls=%d shown=%d", calls.Load(), len(a.history.shown))
	}

	// Switch to chat 1 and back to chat 0: previews must restore instantly from RAM cache.
	press(a, tcell.KeyDown)
	refresh(t, a)
	press(a, tcell.KeyUp)
	refresh(t, a)
	if calls.Load() != 2 || len(a.history.shown) != 2 || a.previews.busy {
		t.Fatalf("chat switch did not restore cached previews instantaneously: calls=%d shown=%d busy=%v", calls.Load(), len(a.history.shown), a.previews.busy)
	}

	// Turning F2 off must wipe the session preview cache completely.
	press(a, tcell.KeyF2)
	a.draw()
	if len(a.previewCache.entries) != 0 {
		t.Fatal("session preview cache survived F2 disable")
	}
}

func TestParallelPreviewsAvoidHeadOfLineBlocking(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, _, api := fixture(t, 110, 36)
	h := &a.history
	stickerID := h.items[len(h.items)-2].ID
	blockSticker := make(chan struct{})
	defer close(blockSticker)
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if m.ID == stickerID {
			select {
			case <-blockSticker:
			case <-ctx.Done():
				return model.ImageData{}, ctx.Err()
			}
		}
		return api.LoadImage(ctx, m, size)
	})
	press(a, tcell.KeyF2)
	a.draw()
	// Even while the newest sticker is stalled, the photo above it finishes immediately.
	r := take(t, a.previews.done)
	if r.message.ID == stickerID || r.err != nil {
		t.Fatalf("blocked sticker stalled the other visible photo: got %+v", r)
	}
	a.previewReady(r)
	a.draw()
	if len(h.shown) != 1 || h.shown[0].id == stickerID {
		t.Fatalf("photo was not rendered while sticker was still loading: %+v", h.shown)
	}
	press(a, tcell.KeyF2)
	a.draw()
}
