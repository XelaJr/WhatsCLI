package tui

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/jpeg"
	"image/png"
	"strings"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
	"golang.org/x/image/bmp"
)

type photoClipboard struct {
	delayedClipboard
	image    []byte
	imageErr error
	reads    int
}

func (c *photoClipboard) ReadImage(ctx context.Context, limit int) ([]byte, error) {
	c.reads++
	if len(c.image) > limit {
		return nil, clipboard.ErrTooLarge
	}
	if c.imageErr != nil {
		return nil, c.imageErr
	}
	return c.image, ctx.Err()
}

type photoSend struct {
	req  model.SendRequest
	data []byte
}
type photoAPI struct {
	*fake
	photos []photoSend
	failAt int
}

func (f *photoAPI) SendImage(ctx context.Context, req model.SendRequest, data []byte) (model.Message, error) {
	f.photos = append(f.photos, photoSend{req, data})
	if f.failAt == len(f.photos) {
		return model.Message{}, model.ErrUnknown
	}
	return model.Message{}, ctx.Err()
}

func photoFixture(t testing.TB) (*app, tcell.SimulationScreen, *photoAPI, *photoClipboard) {
	t.Helper()
	a, s, f := fixture(t, 104, 28)
	api := &photoAPI{fake: f}
	c := &photoClipboard{image: demoSticker(t)}
	c.data = "fallback"
	a.api, a.clip.desktop = api, c
	press(a, tcell.KeyEnter)
	return a, s, api, c
}

func pastePhoto(t testing.TB, a *app, k tcell.Key) {
	t.Helper()
	press(a, k)
	if a.clip.read == nil {
		t.Fatal("no desktop request")
	}
	a.clipboardReady(take(t, a.clip.read))
}

func TestDraftPhotoClipboardAndCaption(t *testing.T) {
	a, s, f, c := photoFixture(t)
	press(a, tcell.KeyCtrlR, tcell.KeyEnter)
	d := a.draft()
	reply := d.replyTo
	a.insert("Un [image] literal 🌺")
	press(a, tcell.KeyCtrlA, tcell.KeyCtrlV, tcell.KeyEnter)
	if len(f.requests) != 0 || a.clip.target == nil || d.pending {
		t.Fatal("sent stale draft")
	}
	a.clipboardReady(take(t, a.clip.read))
	a.draw()
	if d.value != "Un [image] literal 🌺" || d.selecting || d.photos.count() != 1 || c.reads != 1 ||
		strings.Count(painted(s), "[image]") != 2 || d.photos[0].thumb.tile.rows != 0 {
		t.Fatal("image replaced the caption or appeared with F2 off", painted(s))
	}
	press(a, tcell.KeyF2)
	a.draw()
	if d.photos[0].thumb.tile.rows < 2 || !strings.Contains(painted(s), "[image]") {
		t.Fatal("missing preview")
	}
	press(a, tcell.KeyCtrlP)
	a.draw()
	if strings.Contains(painted(s), "[image]") {
		t.Fatal("draft visible while masked")
	}
	press(a, tcell.KeyCtrlP)
	refresh(t, a)
	press(a, tcell.KeyF2)
	before := d.composition
	press(a, tcell.KeyTab, tcell.KeyDown, tcell.KeyEnter)
	if a.draft().photos.count() != 0 {
		t.Fatal("attachment crossed chats")
	}
	press(a, tcell.KeyTab, tcell.KeyUp, tcell.KeyEnter)
	if a.draft().composition != before {
		t.Fatal("lost draft")
	}
	press(a, tcell.KeyEnter)
	a.sent(take(t, a.sends))
	if len(f.requests) != 0 || len(f.photos) != 1 || d.photos.count() != 0 || d.pending || a.draftImageBytes() != 0 {
		t.Fatal("wrong send or retained data")
	}
	got := f.photos[0]
	if got.req.ChatID != a.selected.ID || got.req.ReplyTo != reply || reply == "" || got.req.Text != before.value || got.req.Key == "" ||
		!bytes.Equal(got.data, before.photos[0].jpeg) {
		t.Fatalf("invalid request %#v", got.req)
	}
}

func TestPhotoPasteBoundaries(t *testing.T) {
	a, _, f, c := photoFixture(t)
	a.insert("mantener")
	press(a, tcell.KeyCtrlA)
	d := a.draft()
	d.key = "unchanged"
	before := d.composition
	for _, err := range []error{clipboard.ErrNoImage, clipboard.ErrUnavailable, clipboard.ErrTooLarge, context.DeadlineExceeded, model.ErrInvalid} {
		c.imageErr = err
		pastePhoto(t, a, tcell.KeyF5)
		if d.composition != before || a.clip.timeout != nil || a.notice == "" {
			t.Fatal("failed image changed draft or read text", err)
		}
	}
	c.imageErr = nil
	c.image = []byte("bad PNG")
	pastePhoto(t, a, tcell.KeyCtrlV)
	if d.composition != before {
		t.Fatal("malformed image replaced selection with alternative text")
	}
	c.imageErr = clipboard.ErrNoImage
	pastePhoto(t, a, tcell.KeyCtrlV)
	if d.value != "fallback" || d.selecting {
		t.Fatal("ordinary text paste broken")
	}
	press(a, tcell.KeyCtrlF)
	reads := c.reads
	pastePhoto(t, a, tcell.KeyCtrlV)
	if c.reads != reads || a.history.search.value != "fallback" {
		t.Fatal("search accessed an image")
	}
	press(a, tcell.KeyEsc)
	a.opts.ReadOnly = true
	press(a, tcell.KeyCtrlV, tcell.KeyF5)
	if a.clip.target != nil {
		t.Fatal("pasted into read-only chat")
	}
	a.opts.ReadOnly = false
	a.api = f.fake // text-only shared session
	c.image, c.imageErr = demoSticker(t), nil
	pastePhoto(t, a, tcell.KeyCtrlV)
	if d.photos.count() != 0 || !strings.Contains(a.notice, "sesión") {
		t.Fatal("shared client accepted image")
	}
}

func TestPhotoPasteRecoveryAndLimits(t *testing.T) {
	a, _, f, _ := photoFixture(t)
	for range 4 {
		pastePhoto(t, a, tcell.KeyF5)
	}
	d := a.draft()
	pics := d.photos
	pastePhoto(t, a, tcell.KeyCtrlV)
	if pics.count() != 4 || d.photos != pics || !strings.Contains(a.notice, "4") {
		t.Fatal("photo count limit failed")
	}
	press(a, tcell.KeyBackspace2, tcell.KeyCtrlD)
	if d.photos.count() != 2 || d.photos[1] != pics[1] {
		t.Fatal("did not remove last photos")
	}
	a.insert("pie")
	f.failAt = 2
	press(a, tcell.KeyEnter)
	pastePhoto(t, a, tcell.KeyF5)
	newer := d.photos[0]
	a.sent(take(t, a.sends))
	if len(f.photos) != 2 || f.photos[0].req.Text != "pie" || f.photos[1].req.Text != "" || f.photos[0].req.Key == f.photos[1].req.Key ||
		d.photos[0] != newer || len(d.unsent) != 1 {
		t.Fatal("partial failure lost draft or duplicated caption")
	}
	press(a, tcell.KeyCtrlY)
	if d.value != "" || d.photos.count() != 1 || d.photos[0] != pics[1] || d.issue == "" {
		t.Fatal("recovered delivered photo")
	}
	pastePhoto(t, a, tcell.KeyF5)
	press(a, tcell.KeyCtrlD)
	press(a, tcell.KeyEnter)
	a.sent(take(t, a.sends))
	if len(f.photos) != 3 || f.photos[1].req != f.photos[2].req || d.photos.count() != 0 {
		t.Fatal("retry changed key")
	}
	press(a, tcell.KeyCtrlY)
	if d.photos[0] != newer {
		t.Fatal("newer image-only draft lost on recovery")
	}
	press(a, tcell.KeyCtrlU)
	if a.draftImageBytes() != 0 {
		t.Fatal("retained photos after Ctrl+U")
	}
}

func TestPhotoPasteDoesNotCrossFocusOrRecovery(t *testing.T) {
	for _, action := range []string{"blur", "chat", "recovery", "lock", "logout"} {
		t.Run(action, func(t *testing.T) {
			a, _, _, _ := photoFixture(t)
			press(a, tcell.KeyCtrlV)
			r := take(t, a.clip.read)
			if r.photo == nil {
				t.Fatal("image not prepared")
			}
			switch action {
			case "blur":
				a.event(tcell.NewEventFocus(false))
			case "chat":
				press(a, tcell.KeyTab, tcell.KeyDown, tcell.KeyEnter)
			case "recovery":
				d := a.draft()
				d.pending = true
				a.sent(sendResult{chatID: a.selected.ID, draft: d, err: model.ErrOffline, content: composition{photos: draftPhotos{r.photo}}})
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			}
			before := a.draftImageBytes()
			a.clipboardReady(r)
			if a.draftImageBytes() != before || a.clip.target != nil {
				t.Fatal("accepted obsolete paste")
			}
		})
	}
}

func TestPrepareClipboardPhoto(t *testing.T) {
	src := image.NewNRGBA(image.Rect(0, 0, 5000, 8))
	var data bytes.Buffer
	if err := png.Encode(&data, src); err != nil {
		t.Fatal(err)
	}
	data.WriteString("private-metadata")
	photo, err := preparePhoto(t.Context(), data.Bytes(), false)
	if err != nil {
		t.Fatal(err)
	}
	img, err := jpeg.Decode(bytes.NewReader(photo.jpeg))
	if err != nil || img.Bounds().Dx() != 4096 || img.Bounds().Dy() != 7 || bytes.Contains(photo.jpeg, []byte("private-metadata")) {
		t.Fatal("incorrect conversion", err)
	}
	r, g, b, _ := img.At(0, 0).RGBA()
	if r < 65000 || g < 65000 || b < 65000 {
		t.Fatal("transparent image sent on black")
	}
	data.Reset()
	if err := bmp.Encode(&data, testPattern(24, 18).pixels); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePhoto(t.Context(), data.Bytes(), true); err != nil {
		t.Fatal("DIB screenshot failed", err)
	}
	data.Reset()
	if err := png.Encode(&data, image.NewGray(image.Rect(0, 0, 8193, 1))); err != nil {
		t.Fatal(err)
	}
	if _, err := preparePhoto(t.Context(), data.Bytes(), false); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("oversized raster accepted")
	}
}

func TestCompactDraftPhotos(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	a, s, _, _ := photoFixture(t)
	s.SetSize(32, 11)
	press(a, tcell.KeyF2, tcell.KeyCtrlR, tcell.KeyEnter)
	a.insert("hola\nsegunda\ntercera")
	for range 4 {
		pastePhoto(t, a, tcell.KeyCtrlV)
	}
	a.draw()
	if strings.Count(painted(s), "[image]") != 4 || a.layout.bodyRows < 1 || !strings.Contains(painted(s), "tercera") {
		t.Fatal("clipped attachments or input", painted(s))
	}
}

func BenchmarkPrepareClipboardPhoto(b *testing.B) {
	data, err := (demo.Transport{}).DownloadImage(b.Context(), []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := preparePhoto(b.Context(), data, false); err != nil {
			b.Fatal(err)
		}
	}
}

func TestDraftGraphicsDoNotSurviveRemoval(t *testing.T) {
	for name, protocol := range map[string]imageProtocol{"kitty": kittyProtocol, "sixel": sixelProtocol, "iterm": itermProtocol} {
		t.Run(name, func(t *testing.T) {
			a, s, _, _ := photoFixture(t)
			a.history.set(model.Messages{})
			var out bytes.Buffer
			g := &terminalGraphics{out: &out, protocol: protocol, reported: image.Pt(10, 20)}
			a.p.graphics = g
			t.Cleanup(func() { a.p.begin(); a.p.show(false); g.workers.Wait() })
			pastePhoto(t, a, tcell.KeyCtrlV)
			a.draw()
			if len(g.last) != 0 || !strings.Contains(painted(s), "[image]") {
				t.Fatal("F2 off exposed pixels or lost label")
			}
			press(a, tcell.KeyF2)
			a.draw()
			if len(g.last) != 1 || !g.last[0].ephemeral || g.last[0].y+g.last[0].rows >= a.layout.inputY {
				t.Fatal("draft thumbnail not confined to composer")
			}
			for g.render != nil {
				buf, ok := <-g.render.strips
				if err := g.drawStrip(buf, ok); err != nil {
					t.Fatal(err)
				}
			}
			finishTransfer(t, a)
			if out.Len() == 0 {
				t.Fatal("no pixels rendered")
			}
			out.Reset()
			a.insert("pie")
			a.draw()
			a.insert(" de foto")
			a.draw()
			if out.Len() != 0 || g.render != nil || g.upload != nil {
				t.Fatal("typing retransmitted the photo")
			}
			press(a, tcell.KeyCtrlD)
			a.draw()
			if len(g.last)+len(g.resident)+len(g.rasterCache) != 0 || strings.Contains(painted(s), "[image]") || a.draft().value != "pie de foto" {
				t.Fatal("removal kept pixels or lost the caption")
			}
		})
	}
}
