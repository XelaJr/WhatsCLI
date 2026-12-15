package tui

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func TestPrivacyToggleIsIndependentOfManualMask(t *testing.T) {
	a, s, f := fixture(t, 96, 25)
	press(a, tcell.KeyEnter, tcell.KeyF3)
	typeText(a, "borrador")
	a.event(tcell.NewEventFocus(false))
	a.draw()
	if !strings.Contains(painted(s), "borrador") || !strings.Contains(painted(s), "Visible sin foco") {
		t.Fatal("inactive chat disappeared despite the preference")
	}
	if _, _, visible := s.GetCursor(); visible {
		t.Fatal("inactive cursor left visible")
	}
	a.markVisible()
	press(a, tcell.KeyF2, tcell.KeyF3, tcell.KeyEnter)
	typeText(a, "ignorar")
	a.event(tcell.NewEventMouse(2, 2, tcell.Button1, tcell.ModNone))
	if a.marking != "" || a.focus != composer || a.draft().value != "borrador" || len(f.requests) != 0 ||
		a.display != (model.Display{KeepVisible: true}) {
		t.Fatal("inactive pane accepted input or marked read")
	}
	a.event(tcell.NewEventFocus(true))
	if a.revalidating {
		t.Fatal("unnecessary privacy curtain when returning to a visible pane")
	}
	press(a, tcell.KeyCtrlP)
	a.event(tcell.NewEventFocus(false))
	a.event(tcell.NewEventFocus(true))
	press(a, tcell.KeyF3)
	a.draw()
	if !a.hidden || !a.display.KeepVisible || strings.Contains(painted(s), "borrador") {
		t.Fatal("focus event or shortcut bypassed the manual mask")
	}
	press(a, tcell.KeyCtrlP)
	refresh(t, a)
	press(a, tcell.KeyF3)
	a.event(tcell.NewEventFocus(false))
	a.draw()
	if strings.TrimSpace(painted(s)) != "" {
		t.Fatal("could not restore the default privacy behavior")
	}
	a.event(tcell.NewEventFocus(true))
	if !a.revalidating {
		t.Fatal("private content shown without revalidation")
	}
}

func TestVisibleInactiveChatStillReceivesLocks(t *testing.T) {
	a, s, _ := fixture(t, 90, 24)
	press(a, tcell.KeyEnter, tcell.KeyF3)
	typeText(a, "privado")
	a.event(tcell.NewEventFocus(false))
	a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
	a.draw()
	if a.selected.ID != "" || strings.Contains(painted(s), "privado") {
		t.Fatal("inactive pane kept a locked chat on screen")
	}
}

func TestPairingAlwaysProtected(t *testing.T) {
	s := simulation(t, 120, 45)
	a := newApp(s, nil, Options{})
	a.display.KeepVisible = true
	a.apply(snapshot{status: model.Status{State: "pairing", QR: "synthetic"}})
	press(a, tcell.KeyF2, tcell.KeyF3)
	a.draw()
	if !strings.ContainsAny(painted(s), "▀█▄") || !a.display.KeepVisible || a.display.ShowMedia {
		t.Fatal("pairing accepted a display shortcut")
	}
	a.event(tcell.NewEventFocus(false))
	a.draw()
	if strings.TrimSpace(painted(s)) != "" {
		t.Fatal("inactive QR is visible")
	}
}

func TestDisplayShortcutsAndStateInHelp(t *testing.T) {
	a, s, _ := fixture(t, 90, 24)
	press(a, tcell.KeyF1)
	a.draw()
	if view := painted(s); !strings.Contains(view, "Fotos y stickers · Ocultos") || !strings.Contains(view, "perder el foco · Sí") {
		t.Fatal("default settings missing from help")
	}
	press(a, tcell.KeyF2, tcell.KeyF3)
	a.draw()
	if view := painted(s); !strings.Contains(view, "Fotos y stickers · Visibles") || !strings.Contains(view, "perder el foco · No") {
		t.Fatal("toggle state did not update in help")
	}
	if a.previews.busy || !a.help || a.selected.ID == "" {
		t.Fatal("shortcut left help, lost the chat or downloaded unseen media")
	}
	press(a, tcell.KeyEsc)
	// No network or decoding while restoring the previous snapshot.
	a.draw()
	if a.previews.busy || !a.revalidating {
		t.Fatal("loading before revalidation")
	}
}

func TestCompactDisplayHints(t *testing.T) {
	a, s, _ := fixture(t, 32, 11)
	for _, k := range []tcell.Key{tcell.KeyEnter, tcell.KeyCtrlF, tcell.KeyEsc, tcell.KeyEsc} {
		press(a, k)
		a.draw()
		if !strings.Contains(painted(s), "^P Ocultar  F1 Ayuda  ^C Salir") {
			t.Fatalf("missing compact shortcuts after %v\n%s", k, painted(s))
		}
	}
	press(a, tcell.KeyF3)
	a.draw()
	if a.layout.mainWidth != 0 || !strings.Contains(strings.Split(painted(s), "\n")[1], "Visible sin foco") {
		t.Fatal("privacy indicator missing on compact list")
	}
	press(a, tcell.KeyF1, tcell.KeyF2)
	a.draw()
	view := painted(s)
	for _, hint := range []string{"F2 Fotos y stickers · Visibles", "F3 Ocultar sin foco · No", "F4 Ampliar"} {
		if !strings.Contains(view, hint) {
			t.Fatalf("missing %q in compact help\n%s", hint, view)
		}
	}
	if a.notice != "" {
		t.Fatal("stale setting confirmation behind help")
	}
}

type testDisplayStore struct {
	start             model.Display
	writes            chan model.Display
	wait              chan struct{}
	readErr, writeErr error
}

func (s testDisplayStore) Display(context.Context) (model.Display, error) { return s.start, s.readErr }
func (s testDisplayStore) SaveDisplay(ctx context.Context, d model.Display) error {
	s.writes <- d
	select {
	case <-s.wait:
		return s.writeErr
	case <-ctx.Done():
		return ctx.Err()
	}
}

func TestDisplayStorageErrorsArePrivate(t *testing.T) {
	failure := errors.New("SENSITIVE_DATABASE_ERROR")
	t.Run("read", func(t *testing.T) {
		a, screen, _ := fixture(t, 96, 25)
		a.opts.Display = testDisplayStore{
			start: model.Display{ShowMedia: true, KeepVisible: true}, readErr: failure,
		}
		a.initDisplay()
		a.draw()
		if a.display != (model.Display{}) || a.previews.busy || a.saveDisplay != nil ||
			strings.Contains(painted(screen), "SENSITIVE") || !strings.Contains(painted(screen), "privacidad") {
			t.Fatal("reading settings did not fail closed")
		}
		press(a, tcell.KeyF3)
		if !a.display.KeepVisible || !strings.Contains(a.notice, "esta ventana") {
			t.Fatal("a temporary setting was not identified")
		}
	})
	t.Run("write", func(t *testing.T) {
		s := watchScreen{simulation(t, 110, 30), make(chan string, 32)}
		wait := make(chan struct{})
		close(wait)
		store := testDisplayStore{writes: make(chan model.Display, 1), wait: wait, writeErr: failure}
		a := newApp(s, demoAPI(t), Options{Display: store})
		done := make(chan error, 1)
		go func() { done <- a.run(t.Context()) }()
		for !strings.Contains(take(t, s.frames), "Quedamos") {
		}
		s.InjectKey(tcell.KeyF3, 0, 0)
		for {
			view := take(t, s.frames)
			if strings.Contains(view, "SENSITIVE") {
				t.Fatal("setting error disclosed details")
			}
			if strings.Contains(view, "esta ventana") && strings.Contains(view, "Visible sin foco") {
				break
			}
		}
		s.InjectKey(tcell.KeyCtrlC, 0, 0)
		if err := take(t, done); err != nil {
			t.Fatal(err)
		}
	})
}

func TestSettingsWorkerFlushesLastChangeOnExit(t *testing.T) {
	f := demoAPI(t)
	s := watchScreen{simulation(t, 110, 30), make(chan string, 32)}
	store := testDisplayStore{start: model.Display{KeepVisible: true}, writes: make(chan model.Display, 8), wait: make(chan struct{})}
	a := newApp(s, f, Options{Display: store})
	done := make(chan error, 1)
	go func() { done <- a.run(t.Context()) }()
	for !strings.Contains(take(t, s.frames), "Quedamos") {
	}
	s.InjectKey(tcell.KeyF3, 0, 0)
	if got := take(t, store.writes); got != (model.Display{}) {
		t.Fatal("initial preferences not loaded")
	}
	s.InjectKey(tcell.KeyF1, 0, 0)
	s.InjectKey(tcell.KeyF2, 0, 0)
	s.InjectKey(tcell.KeyF3, 0, 0)
	// Input and help must not wait behind the first database write.
	for !strings.Contains(take(t, s.frames), "perder el foco · No") {
	}
	s.InjectKey(tcell.KeyCtrlC, 0, 0)
	close(store.wait)
	if err := take(t, done); err != nil {
		t.Fatal(err)
	}
	if last := take(t, store.writes); !last.KeepVisible || !last.ShowMedia || len(store.writes) > 0 {
		t.Fatal("wrong final preferences", last)
	}
}

func TestIgnorePasteAcrossInactivePane(t *testing.T) {
	a, _, _ := fixture(t, 96, 24)
	press(a, tcell.KeyEnter, tcell.KeyF3)
	a.event(tcell.NewEventPaste(true))
	typeText(a, "partial")
	a.event(tcell.NewEventFocus(false))
	a.event(tcell.NewEventFocus(true))
	a.event(tcell.NewEventPaste(false))
	if a.draft().value != "" {
		t.Fatal("paste resumed across focus loss")
	}
}

func TestNoMediaOnRemoteClient(t *testing.T) {
	a, s, _ := fixture(t, 96, 24)
	a.previews.source = nil
	press(a, tcell.KeyF2)
	a.draw()
	if a.display.ShowMedia || !strings.Contains(painted(s), "comparte") {
		t.Fatal("shared client announced unsupported downloads")
	}
}
