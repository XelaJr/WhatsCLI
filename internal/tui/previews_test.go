package tui

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func finishPreviews(t testing.TB, a *app) {
	t.Helper()
	// Decoding the full-size fixtures under the race detector can take
	// longer than the ordinary event timeout on slower runners.
	deadline := time.After(15 * time.Second)
	for n := 0; a.previews.busy; n++ {
		// At most a thumbnail and an improvement per message, plus a
		// previously cancelled job that can still be unwinding.
		if n > 2*len(a.history.items) {
			t.Fatal("repeated preview work")
		}
		select {
		case result := <-a.previews.done:
			a.previewReady(result)
		case <-deadline:
			t.Fatal("image worker timed out")
		}
		a.draw()
	}
}

func TestInlineMediaIsOptInAndIncremental(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, s, f := fixture(t, 110, 36)
	meter := &metered{Screen: s}
	a.p.screen = meter
	press(a, tcell.KeyEnter)
	typeText(a, "borrador")
	a.draw()
	if a.previews.done != nil || strings.Contains(painted(s), "▀") {
		t.Fatal("downloaded or drew media without consent")
	}
	rows := len(a.history.rows)
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if len(a.history.previews) != 2 || len(a.history.rows) <= rows {
		t.Fatal("should only load the visible photo and sticker")
	}
	if view := painted(s); !strings.Contains(view, "Mira cómo se ve") || !strings.Contains(view, "borrador") || strings.Count(view, "▀") < 100 {
		t.Fatalf("missing pixels, caption or draft\n%s", view)
	}
	meter.put, meter.frames = 0, 0
	a.draw()
	if meter.frames != 0 || meter.put != 0 || a.previews.busy {
		t.Fatal("unchanged frame reloaded the image")
	}
	typeText(a, "!")
	a.draw()
	if meter.put > 2 || a.previews.busy {
		t.Fatal("typing repainted media", meter.put)
	}
	press(a, tcell.KeyF2)
	a.draw()
	if strings.Contains(painted(s), "▀") || a.previews.busy || len(a.history.previews) != 0 ||
		len(a.history.rows) != rows || a.draft().value != "borrador!" || len(f.requests) != 0 {
		t.Fatal("turning off previews did not restore the text layout and draft")
	}
}

func TestPreviewsKeepReadingPosition(t *testing.T) {
	a, _, _ := fixture(t, 84, 19)
	press(a, tcell.KeyEnter)
	h := &a.history
	page := slices.Clone(h.items)
	page[len(page)-2].Text += strings.Repeat(" una línea larga", 35)
	h.set(model.Messages{Items: page})
	a.draw()
	bottom := func() row { return h.rows[len(h.rows)-h.scroll-1] }
	a.scroll(4)
	start := bottom()
	if start.start <= 0 {
		t.Fatal("expected a wrapped line")
	}
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if bottom() != start {
		t.Fatalf("reading position moved from %+v to %+v", start, bottom())
	}
	// Scroll until a partially visible photo reaches the bottom of the
	// window, then collapse it to the last line of its own caption.
	for i, r := range h.rows {
		if r.start == previewRow && int(r.item) == len(page)-3 {
			h.scroll = len(h.rows) - i - 1
			break
		}
	}
	a.draw()
	finishPreviews(t, a)
	before := bottom()
	if before.start != previewRow || before.end != 0 {
		t.Fatalf("loading the photo moved its top line: %+v", before)
	}
	press(a, tcell.KeyF2)
	a.draw()
	if r := bottom(); r.item != before.item || r.start < 0 || int(r.end) != len(h.bodies[r.item]) {
		t.Fatalf("lost the caption when hiding the photo: %+v", r)
	}
	previous := h.rows[len(h.rows)-h.scroll-2]
	press(a, tcell.KeyUp)
	if bottom() != previous {
		t.Fatal("first scroll after hiding previews did not move up")
	}
}

type imageSourceFunc func(context.Context, model.Message, model.ImageSize) (model.ImageData, error)

func (fn imageSourceFunc) LoadImage(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
	return fn(ctx, m, size)
}

func TestTextOnlyMediaBecomesAvailableDuringSync(t *testing.T) {
	a, screen, _ := fixture(t, 78, 30)
	h := &a.history
	ready := slices.Clone(h.items[len(h.items)-3 : len(h.items)-1])
	legacy := slices.Clone(ready)
	for i := range legacy {
		legacy[i].Media, legacy[i].MediaMissing = nil, true
	}
	h.set(model.Messages{Items: legacy})
	a.draw()
	rows := len(h.rows)
	press(a, tcell.KeyF2)
	a.draw()
	if view := painted(screen); a.previews.done != nil || len(h.rows) != rows ||
		strings.Count(view, "Solo texto") != 2 || strings.Contains(view, "Vista no disponible") {
		t.Fatalf("text-only history should not start a load or reserve extra rows\n%s", view)
	}
	// A repeated history event only changes the local availability flag.
	// No keypress, reconnect or change to the caption is required.
	for i := range legacy {
		ready[i].Media = nil
	}
	thumb := demoSticker(t)
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		return model.ImageData{Bytes: thumb, Size: model.PreviewSize}, ctx.Err()
	})
	a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), page: model.Messages{Items: ready}})
	a.draw()
	finishPreviews(t, a)
	if view := painted(screen); len(h.shown) != 2 || strings.Contains(view, "Solo texto") {
		t.Fatalf("a resync should load both visible images automatically\n%s", view)
	}
}

func TestPreviewsLoadOnScrollAndRetryOnlyOnReturn(t *testing.T) {
	a, screen, api := fixture(t, 78, 18)
	h := &a.history
	page := slices.Clone(h.items)
	recent := page[len(page)-2].ID
	older := page[0].ID
	// Keep just the newest sticker and the older photo, far apart.
	page = slices.Delete(page, len(page)-3, len(page)-2)
	h.set(model.Messages{Items: page})
	var calls []string
	a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		calls = append(calls, m.ID)
		if m.ID == older && len(calls) == 2 {
			return model.ImageData{}, model.ErrNotFound
		}
		return api.LoadImage(ctx, m, size)
	})
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if !slices.Equal(calls, []string{recent}) || len(h.shown) != 1 {
		t.Fatal("loaded an offscreen attachment", calls)
	}
	top := func() {
		t.Helper()
		for i := 0; i < len(page) && h.scroll < len(h.rows)-a.layout.bodyRows; i++ {
			press(a, tcell.KeyPgUp)
			a.draw()
			finishPreviews(t, a)
		}
	}
	top()
	if !slices.Equal(calls, []string{recent, older}) || !strings.Contains(painted(screen), "No se pudo descargar") {
		t.Fatal("photo was not loaded on entering the viewport", calls)
	}
	for range 3 {
		a.draw()
		finishPreviews(t, a)
	}
	a.newest()
	a.draw()
	finishPreviews(t, a)
	if len(calls) != 2 || len(h.shown) != 1 || h.shown[0].id != recent {
		t.Fatal("redraw retried a failure or refetched the cached sticker", calls)
	}
	top()
	if !slices.Equal(calls, []string{recent, older, older}) || len(h.shown) != 1 || h.shown[0].id != older {
		t.Fatal("failed photo did not recover when scrolled back into view", calls)
	}
}

func TestBrokenThumbnailFallsBackOnce(t *testing.T) {
	for _, downloaded := range []bool{false, true} {
		a, _, _ := fixture(t, 80, 24)
		m := a.history.items[len(a.history.items)-2]
		a.history.set(model.Messages{Items: []model.Message{m}})
		var requests []model.ImageSize
		a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
			requests = append(requests, size)
			if size == model.FullSize {
				return model.ImageData{Bytes: m.Media.Thumbnail, Size: size}, nil
			}
			if downloaded {
				size = model.FullSize
			}
			return model.ImageData{Bytes: []byte("\xff\xd8\xfftruncated"), Size: size, CanDownload: !downloaded}, nil
		})
		press(a, tcell.KeyF2)
		a.draw()
		finishPreviews(t, a)
		if downloaded {
			if len(requests) != 1 || len(a.history.shown) != 0 {
				t.Fatal("repeated the same broken download")
			}
		} else if !slices.Equal(requests, []model.ImageSize{model.PreviewSize, model.FullSize}) || len(a.history.shown) != 1 {
			t.Fatal("could not display the attachment after a corrupt embedded preview")
		}
	}
}

func TestPreviewWorkerCanExitWithFullQueue(t *testing.T) {
	a, _, _ := fixture(t, 90, 22)
	ctx, cancel := context.WithCancel(t.Context())
	a.ctx = ctx
	// Scrolling can leave results from cancelled jobs in the queue.
	// At shutdown the event loop no longer consumes them.
	a.previews.done = make(chan previewResult, 1)
	a.previews.done <- previewResult{}
	defer func() { <-a.previews.done }()
	a.loadImage(&previewJob{}, nil)
	cancel()
	done := make(chan struct{})
	go func() {
		a.wg.Wait()
		close(done)
	}()
	take(t, done)
}

func TestLatePreviewCannotSurviveNavigationOrPrivacy(t *testing.T) {
	for _, action := range []string{"disable", "hide", "blur", "chat", "delete", "lock", "logout", "scroll"} {
		t.Run(action, func(t *testing.T) {
			t.Setenv("NO_COLOR", "")
			a, s, _ := fixture(t, 100, 24)
			started := make(chan struct{})
			var startOnce sync.Once
			a.previews.source = imageSourceFunc(func(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
				startOnce.Do(func() { close(started) })
				<-ctx.Done()
				return model.ImageData{Bytes: m.Media.Thumbnail, Size: size}, nil
			})
			press(a, tcell.KeyF2)
			a.draw()
			take(t, started)
			job := a.previews.active
			if job == nil {
				t.Fatal("missing job")
			}
			switch action {
			case "disable":
				press(a, tcell.KeyF2)
			case "hide":
				press(a, tcell.KeyCtrlP)
			case "blur":
				a.event(tcell.NewEventFocus(false))
			case "chat":
				press(a, tcell.KeyDown)
			case "scroll":
				press(a, tcell.KeyPgUp)
			case "delete":
				a.history.set(model.Messages{Items: []model.Message{{ID: job.message.ID, ChatID: a.selected.ID, Kind: "deleted"}}})
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			}
			a.draw()
			r := take(t, a.previews.done)
			// Even a successful decode queued just before cancellation
			// must be discarded.
			r.err, r.image = nil, decodePreview(t.Context(), r.message.Media.Thumbnail)
			a.previewReady(r)
			if a.history.previews[job.message.ID] != nil || strings.Contains(painted(s), "▀") || a.previews.active != nil {
				t.Fatal("stale preview retained")
			}
		})
	}
}

func TestPreviewFailureAndRetry(t *testing.T) {
	a, s, f := fixture(t, 90, 22)
	a.previews.source = imageSourceFunc(func(context.Context, model.Message, model.ImageSize) (model.ImageData, error) {
		return model.ImageData{}, errors.New("SENSITIVE_TEST_ERROR")
	})
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if view := painted(s); !strings.Contains(view, "Vista no disponible") || strings.Contains(view, "SENSITIVE") {
		t.Fatal("unsafe or missing failure label")
	}
	a.previews.source = f
	press(a, tcell.KeyCtrlL)
	refresh(t, a)
	finishPreviews(t, a)
	if view := painted(s); strings.Contains(view, "Vista no disponible") || strings.Contains(view, "Cargando") {
		t.Fatal("refresh did not retry failed previews")
	}
}

func TestMediaResizeAndExpiry(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, s, _ := fixture(t, 96, 24)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	for _, dims := range [][2]int{{96, 24}, {32, 11}, {74, 20}, {140, 42}, {40, 25}, {90, 22}} {
		s.SetSize(dims[0], dims[1])
		a.draw()
		finishPreviews(t, a)
		if view := painted(s); !strings.Contains(view, "▀") || !strings.Contains(view, "Escribe") {
			t.Fatalf("bad preview at %v\n%s", dims, view)
		}
	}
	page := slices.Clone(a.history.items)
	for i := range page {
		if page[i].Kind == "image" || page[i].Kind == "sticker" {
			page[i].ExpiresAt = time.Now().Unix() - 1
		}
	}
	a.history.set(model.Messages{Items: page})
	a.draw()
	if len(a.history.previews) != 0 || strings.Contains(painted(s), "▀") || a.previews.busy {
		t.Fatal("expired media on screen")
	}
}

func TestNoMediaWorkInCompactListOrBehindHelp(t *testing.T) {
	a, _, _ := fixture(t, 60, 20)
	press(a, tcell.KeyF2)
	a.draw()
	if a.previews.busy {
		t.Fatal("background chat loaded images")
	}
	press(a, tcell.KeyEnter, tcell.KeyF1)
	a.draw()
	if a.previews.busy {
		t.Fatal("download behind help")
	}
}

func TestNativeMediaFollowsFrameLifecycle(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, _, _ := fixture(t, 110, 36)
	// Offline, each embedded preview is transmitted exactly once.
	a.status.Online, a.status.Synced = false, false
	var out bytes.Buffer
	a.p.graphics = &terminalGraphics{out: &out}
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	if strings.Count(out.String(), "a=t,f=100") != 2 || len(a.p.graphics.last) != 2 || strings.Contains(out.String(), "demo-") {
		t.Fatal("unexpected native transmission")
	}
	out.Reset()
	a.draw()
	if out.Len() != 0 {
		t.Fatal("native data retransmitted without a change")
	}
	a.scroll(1)
	a.draw()
	if !strings.Contains(out.String(), "a=p") || strings.Contains(out.String(), "a=t") {
		t.Fatal("scroll should only reposition native images")
	}
	out.Reset()
	a.event(tcell.NewEventFocus(false))
	a.draw()
	if strings.Count(out.String(), "a=d,d=I") != 2 || len(a.p.graphics.last) != 0 {
		t.Fatal("native data left in the terminal")
	}
}

func BenchmarkTypingWithPreviews(b *testing.B) {
	a, _, _ := fixture(b, 120, 40)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	typeText(a, "Escribiendo una frase")
	a.draw()
	finishPreviews(b, a)
	b.ReportAllocs()
	add := true
	for b.Loop() {
		if add {
			typeText(a, "s")
		} else {
			press(a, tcell.KeyBackspace2)
		}
		add = !add
		a.draw()
	}
}
