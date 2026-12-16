package tui

import (
	"context"
	"image"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/photowindow"
	"github.com/gdamore/tcell/v2"
)

func TestLocalWindowTracksAttachmentWhileTerminalIsUnfocused(t *testing.T) {
	for _, action := range []string{"delete", "lock", "logout", "expire", "hide", "disable"} {
		t.Run(action, func(t *testing.T) {
			a, screen, api := fixture(t, 100, 30)
			started := make(chan image.Point, 1)
			a.openPhoto = func(ctx context.Context, pic *image.RGBA, actual bool) int {
				started <- pic.Rect.Size()
				<-ctx.Done()
				return photowindow.Closed
			}
			t.Cleanup(a.closeWindow)
			press(a, tcell.KeyEnter, tcell.KeyF2)
			typeText(a, "borrador")
			a.draw()
			finishPreviews(t, a)
			if a.window != nil {
				t.Fatal("F2 opened a window without F4")
			}
			if !strings.Contains(painted(screen), "F4 Ampliar en ventana") {
				t.Fatal("the terminal did not explain how to open the full image")
			}
			press(a, tcell.KeyF4, tcell.KeyLeft)
			a.draw()
			finishPreviews(t, a)
			if size := take(t, started); size != image.Pt(1536, 1024) {
				t.Fatalf("viewer got %v", size)
			}
			win := a.window
			a.event(tcell.NewEventFocus(false))
			a.draw()
			a.markVisible()
			if win == nil || a.window != win || strings.Contains(painted(screen), "borrador") ||
				len(api.reads) != 0 || a.previews.busy {
				t.Fatal("focus transfer exposed the chat or closed its viewer")
			}
			switch action {
			case "delete":
				for i := range api.Batch.Messages {
					if api.Batch.Messages[i].ID == win.message.ID {
						api.Batch.Messages[i].Kind = "deleted"
					}
				}
				a.want = all
				refresh(t, a)
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			case "expire":
				a.history.previews[win.message.ID].message.ExpiresAt = time.Now().Unix() - 1
			case "hide":
				a.finishWindow(photowindow.Mask)
			case "disable":
				a.finishWindow(photowindow.HideMedia)
			}
			a.draw()
			if a.window != nil || take(t, win.done) != photowindow.Closed ||
				a.history.detail.full != nil || a.history.zoom != "" {
				t.Fatal("viewer retained a hidden attachment")
			}
		})
	}
}

func TestLocalViewerFailureDoesNotLoop(t *testing.T) {
	a, s, _ := fixture(t, 100, 30)
	a.openPhoto = func(context.Context, *image.RGBA, bool) int { return photowindow.Failed }
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4)
	a.draw()
	finishPreviews(t, a)
	a.finishWindow(take(t, a.window.done))
	refresh(t, a)
	if a.window != nil || !strings.Contains(painted(s), "Sin ventana") || a.history.detail.full == nil {
		t.Fatal("no fallback after display failure")
	}
	typeText(a, "v")
	a.draw()
	if a.window == nil {
		t.Fatal("explicit retry did not reopen the viewer")
	}
	a.closeWindow()
}

func TestWindowsTerminalCanShowPhysicalPixels(t *testing.T) {
	t.Setenv("WT_SESSION", "test")
	a, _, _ := fixture(t, 100, 30)
	pressed := make(chan bool, 1)
	a.openPhoto = func(_ context.Context, pic *image.RGBA, actual bool) int {
		pressed <- actual && pic.Rect.Size() == image.Pt(1536, 1024)
		return photowindow.Closed
	}
	g := &terminalGraphics{out: &testTTY{}, protocol: sixelProtocol, reported: image.Pt(10, 20)}
	a.p.graphics = g
	t.Cleanup(func() { a.p.begin(); a.p.show(false); g.workers.Wait() })
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4, tcell.KeyLeft)
	a.draw()
	finishPreviews(t, a)
	if a.window != nil || a.history.detail.full == nil {
		t.Fatal("F4 bypassed inline Sixel")
	}
	typeText(a, "1")
	a.draw()
	if !take(t, pressed) {
		t.Fatal("used the virtual Sixel grid for the physical 100% view")
	}
	a.finishWindow(take(t, a.window.done))
	refresh(t, a)
	if a.history.zoom != "" || a.window != nil {
		t.Fatal("did not return to conversation")
	}
}

func TestWindowCopyAfterFocusReturns(t *testing.T) {
	a, _, _ := fixture(t, 100, 30)
	dest := &imageDestination{}
	a.clip.desktop = dest
	a.openPhoto = func(context.Context, *image.RGBA, bool) int { return photowindow.Copy }
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4)
	a.draw()
	finishPreviews(t, a)
	a.event(tcell.NewEventFocus(false))
	a.finishWindow(take(t, a.window.done))
	a.draw()
	if a.clip.written != nil || a.window != nil {
		t.Fatal("exported before regaining focus")
	}
	a.event(tcell.NewEventFocus(true))
	refresh(t, a)
	if a.clip.written == nil || a.window != nil || a.history.zoom != "" {
		t.Fatal("did not return to conversation after copy")
	}
	finishImageWrite(t, a)
	if len(dest.png) == 0 {
		t.Fatal("window copy did not reach desktop")
	}
}
