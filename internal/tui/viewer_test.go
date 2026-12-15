package tui

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func TestEnlargeImageAndReturnToDraft(t *testing.T) {
	t.Setenv("NO_COLOR", "")
	a, screen, api := fixture(t, 96, 26)
	press(a, tcell.KeyEnter, tcell.KeyF4)
	typeText(a, "conservar")
	if a.history.zoom != "" || a.previews.busy {
		t.Fatal("viewer bypassed opt-in")
	}
	press(a, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	h := &a.history
	if len(h.shown) != 2 || !strings.Contains(painted(screen), "F4 Ampliar") {
		t.Fatal("missing viewer hint")
	}
	a.scroll(1)
	a.draw()
	photo, sticker := h.shown[0], h.shown[1]
	press(a, tcell.KeyF4)
	a.draw()
	view := painted(screen)
	if h.zoom != photo.id || strings.Contains(view, "conservar") || !strings.Contains(view, "Mira cómo se ve") ||
		!strings.Contains(view, "1 / 2") || h.zoomTile.cols <= h.previews[photo.id].tile.cols {
		t.Fatalf("unexpected enlarged photo\n%s", view)
	}
	a.markVisible()
	a.event(tcell.NewEventPaste(true))
	typeText(a, "descartar")
	a.event(tcell.NewEventPaste(false))
	typeText(a, "ignorar")
	press(a, tcell.KeyRight)
	a.draw()
	if h.zoom != sticker.id || !strings.Contains(painted(screen), "2 / 2") || a.previews.busy || a.marking != "" {
		t.Fatal("unexpected work while changing images")
	}
	press(a, tcell.KeyLeft, tcell.KeyEnter)
	a.draw()
	if h.zoom != "" || h.zoomTile.cells != nil || h.scroll != 1 || a.focus != composer || a.draft().value != "conservar" || len(api.requests) != 0 {
		t.Fatal("lost reading position or changed the draft")
	}
	click := func() { a.event(tcell.NewEventMouse(sticker.Min.X, sticker.Min.Y, tcell.Button1, tcell.ModNone)) }
	click()
	a.draw()
	if h.zoom != sticker.id {
		t.Fatal("could not enlarge the clicked sticker")
	}
	a.event(tcell.NewEventMouse(2, 3, tcell.WheelUp, tcell.ModNone))
	if h.zoom != photo.id {
		t.Fatal("wheel did not switch pictures")
	}
	click()
	a.draw()
	if h.zoom != "" || !strings.Contains(painted(screen), "conservar") {
		t.Fatal("click did not return to conversation")
	}
}

func TestViewerClearsStaleImages(t *testing.T) {
	for _, action := range []string{"disable", "hide", "blur", "delete", "expire", "lock", "logout"} {
		t.Run(action, func(t *testing.T) {
			a, screen, _ := fixture(t, 90, 25)
			press(a, tcell.KeyF2)
			a.draw()
			finishPreviews(t, a)
			press(a, tcell.KeyF4)
			a.draw()
			h := &a.history
			id := h.zoom
			if id == "" {
				t.Fatal("viewer not open")
			}
			switch action {
			case "disable":
				press(a, tcell.KeyF2)
			case "hide":
				press(a, tcell.KeyCtrlP)
			case "blur":
				a.event(tcell.NewEventFocus(false))
			case "delete":
				page := slices.Clone(h.items)
				for i := range page {
					if page[i].ID == id {
						page[i].Kind, page[i].Text = "deleted", ""
					}
				}
				h.set(model.Messages{Items: page})
			case "expire":
				expired := time.Now().Unix() - 1
				h.previews[id].message.ExpiresAt = expired
				for i := range h.items {
					if h.items[i].ID == id {
						h.items[i].ExpiresAt = expired
					}
				}
				h.invalidate()
			case "lock":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			}
			a.draw()
			if h.zoom != "" || h.previews[id] != nil || h.zoomTile.cells != nil || strings.Contains(painted(screen), "←→ Cambiar") {
				t.Fatal("stale image in viewer")
			}
		})
	}
}

func TestEnlargedPhotoWithPrivacyDisabled(t *testing.T) {
	a, screen, _ := fixture(t, 96, 25)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4, tcell.KeyF3)
	id := a.history.zoom
	a.event(tcell.NewEventFocus(false))
	press(a, tcell.KeyRight, tcell.KeyEsc)
	a.draw()
	if view := painted(screen); id == "" || a.history.zoom != id || !strings.Contains(view, "Visible sin foco") ||
		!strings.Contains(view, "faro al atardecer") || a.previews.busy {
		t.Fatal("inactive viewer lost its image or accepted input")
	}
	a.event(tcell.NewEventFocus(true))
	press(a, tcell.KeyCtrlP)
	a.draw()
	if a.history.zoom != "" || strings.Contains(painted(screen), "faro") || len(a.history.previews) != 0 {
		t.Fatal("manual privacy failed in viewer")
	}
}
