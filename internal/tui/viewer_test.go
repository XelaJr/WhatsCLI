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
	if h.zoom != sticker.id || strings.Contains(view, "conservar") || !strings.Contains(view, "[Sticker]") ||
		!strings.Contains(view, "2 / 2") || h.zoomTile.cols <= h.previews[sticker.id].tile.cols {
		t.Fatalf("F4 should open the most recent visible image\n%s", view)
	}
	a.markVisible()
	a.event(tcell.NewEventPaste(true))
	typeText(a, "descartar")
	a.event(tcell.NewEventPaste(false))
	typeText(a, "ignorar")
	press(a, tcell.KeyLeft)
	a.draw()
	finishPreviews(t, a)
	if h.zoom != photo.id || !strings.Contains(painted(screen), "1 / 2") || a.previews.busy || a.marking != "" {
		t.Fatal("unexpected work while changing images")
	}
	if h.detail.full == nil || h.detail.full.pixels == nil || !strings.Contains(painted(screen), "1536 × 1024") {
		t.Fatal("F4 did not load the original attachment in a text terminal")
	}
	typeText(a, "1")
	a.draw()
	start := h.detail.start
	press(a, tcell.KeyRight)
	a.draw()
	if !h.detail.actual || h.detail.start.X <= start.X || h.zoom != photo.id {
		t.Fatal("cannot inspect the pixels of the original photo")
	}
	typeText(a, "0")
	press(a, tcell.KeyRight, tcell.KeyEnter)
	a.draw()
	if h.zoom != "" || h.zoomTile.cells != nil || h.scroll != 1 || a.focus != composer || a.draft().value != "conservar" || len(api.requests) != 0 {
		t.Fatal("lost reading position or changed the draft")
	}
	click := func() { a.event(tcell.NewEventMouse(photo.Min.X, photo.Min.Y, tcell.Button1, tcell.ModNone)) }
	click()
	a.draw()
	if h.zoom != photo.id {
		t.Fatal("click did not open the chosen photo")
	}
	a.event(tcell.NewEventMouse(2, 3, tcell.WheelDown, tcell.ModNone))
	if h.zoom != sticker.id {
		t.Fatal("wheel did not switch pictures")
	}
	click()
	a.draw()
	if h.zoom != "" || !strings.Contains(painted(screen), "conservar") {
		t.Fatal("click did not return to conversation")
	}
}

func TestF4UsesOnlyAnActiveImageSelection(t *testing.T) {
	a, _, _ := fixture(t, 96, 30)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	h := &a.history
	photo, sticker := h.shown[0].id, h.shown[1].id
	// The last message is text. Select the earlier photo for a reply.
	press(a, tcell.KeyCtrlR, tcell.KeyUp, tcell.KeyUp)
	a.draw()
	press(a, tcell.KeyF4)
	if h.zoom != photo || h.reply != photo {
		t.Fatal("F4 ignored the selected photo")
	}
	press(a, tcell.KeyEsc, tcell.KeyTab)
	a.draw()
	press(a, tcell.KeyF4)
	if h.zoom != sticker {
		t.Fatal("an inactive reply selection overrode the latest visible image")
	}
}

func TestF4OpensLastOfSeveralPhotos(t *testing.T) {
	a, _, _ := fixture(t, 96, 42)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	h := &a.history
	photo := h.items[len(h.items)-3]
	older := photo
	older.ID, older.Text = "older", "[Foto] Anterior"
	// Same-second photos retain the order in which the user sees them.
	h.set(model.Messages{Items: []model.Message{older, photo}})
	a.draw()
	finishPreviews(t, a)
	press(a, tcell.KeyF4)
	if len(h.shown) != 2 || h.zoom != photo.ID {
		t.Fatal("F4 did not open the last photo")
	}
}

func TestF4FollowsTheVisibleHistory(t *testing.T) {
	a, _, _ := fixture(t, 96, 26)
	press(a, tcell.KeyEnter, tcell.KeyF2)
	a.draw()
	finishPreviews(t, a)
	h := &a.history
	photo, sticker := h.shown[0], h.shown[1]
	// Scroll just past the sticker. It is still cached below the viewport.
	a.scroll(a.layout.bodyRows + 2 - sticker.Min.Y)
	a.draw()
	press(a, tcell.KeyF4)
	if h.zoom != photo.id || h.previews[sticker.id] == nil {
		t.Fatal("a newer image outside the viewport took precedence")
	}
	press(a, tcell.KeyEsc)
	a.newest()
	a.draw()
	press(a, tcell.KeyF4)
	if h.zoom != sticker.id {
		t.Fatal("F4 did not follow the return to the bottom of the chat")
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
	press(a, tcell.KeyF4, tcell.KeyLeft, tcell.KeyF3)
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
