package tui

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func clipboardEvent(a *app, s string) {
	a.event(tcell.NewEventClipboard([]byte(s)))
}

func TestCtrlVOnlyInsertsRequestedText(t *testing.T) {
	a, s, f := fixture(t, 96, 24)
	press(a, tcell.KeyEnter)
	typeText(a, "antes--después")
	press(a, tcell.KeyHome)
	for range 5 {
		press(a, tcell.KeyRight)
	}
	modified(a, tcell.ModShift, tcell.KeyRight, tcell.KeyRight)
	clipboardEvent(a, "unrequested")
	expectSelection(t, a, "--")
	press(a, tcell.KeyCtrlV)
	clipboardEvent(a, "café\r\n🌍\t\x03\x10\x16\u202e")
	clipboardEvent(a, "extra")
	const want = "antescafé\n🌍 después"
	if a.draft().value != want || a.draft().pos != len("antescafé\n🌍 ") || a.hasSelection() || len(f.requests) != 0 || a.hidden {
		t.Fatalf("unexpected paste %q at %d", a.draft().value, a.draft().pos)
	}
	press(a, tcell.KeyCtrlA)
	if a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, tcell.ModCtrl)) || string(s.GetClipboardData()) != want {
		t.Fatal("Ctrl+C quit or didn't copy")
	}
	press(a, tcell.KeyEsc)
	if !a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, tcell.ModCtrl)) {
		t.Fatal("Ctrl+C without a selection no longer quits")
	}
}

func TestCtrlVAndBracketedPasteHaveIdenticalLimits(t *testing.T) {
	for _, mode := range []string{"direct", "bracketed"} {
		t.Run(mode, func(t *testing.T) {
			a, _, f := fixture(t, 80, 20)
			paste := func(s string) {
				if mode == "direct" {
					press(a, tcell.KeyCtrlV)
					clipboardEvent(a, s)
				} else {
					a.event(tcell.NewEventPaste(true))
					typeText(a, s)
					a.event(tcell.NewEventPaste(false))
				}
			}
			press(a, tcell.KeyEnter)
			a.insert("a👋")
			modified(a, tcell.ModShift, tcell.KeyLeft)
			d := a.draft()
			d.key, d.issue = "same", "unsent"
			before := d.composition
			for _, text := range []string{"", "\x03\x16\x10", strings.Repeat("x", model.MaxTextBytes), strings.Repeat("a", model.MaxTextBytes+1)} {
				paste(text)
				if d.composition != before || len(f.requests) > 0 {
					t.Fatalf("invalid paste of %d bytes modified the draft, retry key or selection", len(text))
				}
			}
			paste("👋")
			if d.selecting || d.value != before.value || d.key != before.key || d.issue != before.issue {
				t.Fatal("identical replacement lost the retry key or left a selection")
			}
			modified(a, tcell.ModShift, tcell.KeyLeft)
			paste(strings.Repeat("b", model.MaxTextBytes-1))
			if len(d.value) != model.MaxTextBytes || d.pos != len(d.value) || d.selecting || d.key != "" || d.issue != "" {
				t.Fatal("exact fit replacement failed")
			}
			press(a, tcell.KeyCtrlA)
			paste("one\r\ntwo\n\n")
			if d.value != "one\ntwo\n\n" || len(f.requests) != 0 {
				t.Fatal("multi-line text lost a line break or sent without Enter")
			}
			press(a, tcell.KeyCtrlK)
			paste("uno\ndos")
			if a.search.value != "uno dos" {
				t.Fatal("filter kept line breaks")
			}
			press(a, tcell.KeyCtrlA)
			paste(strings.Repeat("ñ", 129))
			expectSelection(t, a, "uno dos")
			paste("Clara")
			if a.search.value != "Clara" || a.search.selecting {
				t.Fatal("filter selection was not replaced")
			}
		})
	}
}

func TestCancelledTerminalQueryCannotBeReused(t *testing.T) {
	a, _, _ := fixture(t, 96, 24)
	press(a, tcell.KeyEnter, tcell.KeyCtrlV, tcell.KeyCtrlF, tcell.KeyCtrlV)
	clipboardEvent(a, "old draft")
	if a.history.search.value != "" || a.clip.target != nil {
		t.Fatal("a cancelled reply reached a new field")
	}
	press(a, tcell.KeyCtrlV)
	clipboardEvent(a, "new query")
	if a.history.search.value != "new query" {
		t.Fatal("didn't recover after dropping the old reply")
	}
}

func TestClipboardDuringChatSearchRefresh(t *testing.T) {
	a, _, _ := fixture(t, 96, 24)
	press(a, tcell.KeyCtrlK)
	a.insert("Cla")
	press(a, tcell.KeyCtrlV)
	a.setChats([2]model.Chats{{Items: []model.Chat{{ID: "clara"}}}})
	clipboardEvent(a, "ra")
	if a.search.value != "Clara" {
		t.Fatal("a refresh discarded a paste into an unchanged filter")
	}
}

func TestPasteNeverCrossesFocusRecipientOrVisibility(t *testing.T) {
	for name, change := range map[string]func(*app){
		"blur": func(a *app) {
			a.display.KeepVisible = true
			a.event(tcell.NewEventFocus(false))
			a.event(tcell.NewEventFocus(true))
		},
		"hidden":      func(a *app) { press(a, tcell.KeyCtrlP) },
		"other field": func(a *app) { press(a, tcell.KeyCtrlF) },
		"switch":      func(a *app) { press(a, tcell.KeyTab, tcell.KeyDown, tcell.KeyEnter) },
		"edit":        func(a *app) { press(a, tcell.KeyLeft, tcell.KeyRight) },
		"cancel":      func(a *app) { press(a, tcell.KeyEsc) },
		"revalidate":  func(a *app) { a.reveal() },
		"too small":   func(a *app) { a.event(tcell.NewEventResize(20, 5)) },
		"revoked":     func(a *app) { a.apply(snapshot{status: model.Status{State: "logged_out"}}) },
		"locked": func(a *app) {
			a.apply(snapshot{fields: messages, status: a.status, query: a.messageQuery(), pageErr: model.ErrLocked})
		},
		"expired": func(a *app) { a.clip.asked = time.Now().Add(-terminalTimeout) },
		"help":    func(a *app) { press(a, tcell.KeyF1) },
	} {
		t.Run(name, func(t *testing.T) {
			a, _, f := fixture(t, 95, 24)
			press(a, tcell.KeyEnter)
			a.insert("original")
			press(a, tcell.KeyCtrlV, tcell.KeyEnter)
			if a.clip.target == nil || len(f.requests) > 0 || a.draft().value != "original" {
				t.Fatal("Enter while waiting submitted a stale draft")
			}
			change(a)
			clipboardEvent(a, "unexpected")
			for _, d := range a.drafts {
				if strings.Contains(d.value, "unexpected") {
					t.Fatal("late reply altered draft")
				}
			}
			if a.search.value != "" || a.history.search.value != "" || len(f.requests) > 0 {
				t.Fatal("late reply changed destination")
			}
		})
	}
}

func TestClipboardShortcutsRequireVisibleText(t *testing.T) {
	for name, hide := range map[string]func(*app){
		"login":      func(a *app) { a.opts.LoginOnly = true },
		"qr":         func(a *app) { a.status = model.Status{State: "pairing", QR: "do not copy"} },
		"help":       func(a *app) { a.help = true },
		"zoom":       func(a *app) { a.history.zoom = "picture" },
		"blur":       func(a *app) { a.blurred, a.display.KeepVisible = true, true },
		"masked":     func(a *app) { a.hidden = true },
		"too small":  func(a *app) { a.layout.tooSmall = true },
		"refreshing": func(a *app) { a.revalidating = true },
	} {
		t.Run(name, func(t *testing.T) {
			a, s, _ := fixture(t, 96, 24)
			press(a, tcell.KeyEnter)
			a.insert("private draft")
			press(a, tcell.KeyCtrlA)
			hide(a)
			modified(a, tcell.ModCtrl, tcell.KeyInsert)
			press(a, tcell.KeyCtrlV)
			if len(s.GetClipboardData()) != 0 || a.clip.target != nil {
				t.Fatal("clipboard available outside a visible, interactive chat")
			}
		})
	}
}

func TestClipboardFailureShowsNativeShortcutOnCompactScreen(t *testing.T) {
	a, s, _ := fixture(t, 32, 11)
	press(a, tcell.KeyEnter)
	a.insert("texto previo")
	press(a, tcell.KeyCtrlA, tcell.KeyCtrlV)
	a.draw()
	if !strings.Contains(painted(s), "Esc Cancelar") {
		t.Fatal("missing cancel shortcut")
	}
	a.clipboardReady(clipboardResult{err: context.DeadlineExceeded})
	a.draw()
	expectSelection(t, a, "texto previo")
	if !strings.Contains(painted(s), "Ctrl+Mayús+V") || a.clip.target != nil {
		t.Fatal("missing fallback on a narrow terminal")
	}
}

func TestReadOnlyAndKeyboardHistoryCopy(t *testing.T) {
	a, s, f := fixture(t, 94, 26)
	a.opts.ReadOnly = true
	press(a, tcell.KeyEnter, tcell.KeyCtrlV)
	if a.clip.target != nil {
		t.Fatal("read-only composer requested clipboard")
	}
	press(a, tcell.KeyCtrlR, tcell.KeyUp)
	if a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, 0)) || string(s.GetClipboardData()) != "[Sticker]" {
		t.Fatal("keyboard message copy failed")
	}
	press(a, tcell.KeyEnter, tcell.KeyEsc)
	a.markVisible()
	if len(f.requests)+len(f.reads) != 0 || a.draft().replyTo != "" {
		t.Fatal("reading copied text changed a chat")
	}
	press(a, tcell.KeyCtrlF, tcell.KeyCtrlV)
	clipboardEvent(a, "faro")
	if a.history.search.value != "faro" {
		t.Fatal("read-only search couldn't paste")
	}
}

func TestClipboardShortcutVariants(t *testing.T) {
	a, s, _ := fixture(t, 92, 24)
	press(a, tcell.KeyEnter)
	for _, pair := range [][2]*tcell.EventKey{
		{tcell.NewEventKey(tcell.KeyInsert, 0, tcell.ModShift), tcell.NewEventKey(tcell.KeyInsert, 0, tcell.ModCtrl)},
		{tcell.NewEventKey(tcell.KeyRune, 'V', tcell.ModShift|tcell.ModCtrl), tcell.NewEventKey(tcell.KeyRune, 'C', tcell.ModShift|tcell.ModCtrl)},
		{tcell.NewEventKey(tcell.KeyRune, 'v', tcell.ModMeta), tcell.NewEventKey(tcell.KeyRune, 'c', tcell.ModMeta)},
	} {
		press(a, tcell.KeyCtrlU)
		if a.event(pair[1]) {
			t.Fatal("copy alias quit with no selection")
		}
		a.event(pair[0])
		clipboardEvent(a, "hola")
		press(a, tcell.KeyCtrlA)
		if a.event(pair[1]) || string(s.GetClipboardData()) != "hola" {
			t.Fatalf("copy/paste failed for %s / %s", pair[1].Name(), pair[0].Name())
		}
	}
	a.event(tcell.NewEventKey(tcell.KeyRune, 'v', tcell.ModCtrl|tcell.ModAlt))
	if a.clip.target != nil || a.draft().value != "v" {
		t.Fatal("AltGr recognized as clipboard shortcut")
	}
}

type delayedClipboard struct {
	data string
	gate chan struct{}
	err  error
}

func (c *delayedClipboard) Read(ctx context.Context, limit int) (string, error) {
	if c.gate != nil {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-c.gate:
		}
	}
	if len(c.data) > limit {
		return "", clipboard.ErrTooLarge
	}
	return c.data, c.err
}

func (c *delayedClipboard) Write(ctx context.Context, text string) error {
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.gate:
	}
	if c.err != nil {
		return c.err
	}
	c.data = text
	return nil
}

func TestDesktopCopyBeforePaste(t *testing.T) {
	a, _, f := fixture(t, 100, 26)
	c := &delayedClipboard{data: "old", gate: make(chan struct{})}
	a.clip.desktop = c
	press(a, tcell.KeyEnter)
	a.insert("important")
	press(a, tcell.KeyCtrlA, tcell.KeyCtrlC, tcell.KeyRight, tcell.KeyCtrlV)
	if a.clip.written == nil || a.clip.target == nil || a.clip.read != nil {
		t.Fatal("did not order copy and paste")
	}
	close(c.gate)
	a.copied(take(t, a.clip.written))
	a.clipboardReady(take(t, a.clip.read))
	if c.data != "important" || a.draft().value != "importantimportant" || len(f.requests) > 0 {
		t.Fatal("did not paste the new content after copy")
	}
	c.err = clipboard.ErrUnavailable
	press(a, tcell.KeyCtrlV)
	clipboardEvent(a, "unsolicited")
	a.clipboardReady(take(t, a.clip.read))
	if a.clip.timeout == nil {
		t.Fatal("no terminal fallback")
	}
	clipboardEvent(a, "!")
	if a.draft().value != "importantimportant!" {
		t.Fatal("wrong fallback paste")
	}
}

func TestSlowClipboardDoesNotBlockPrivacyOrExit(t *testing.T) {
	a, _, _ := fixture(t, 100, 26)
	c := &delayedClipboard{data: "do not paste", gate: make(chan struct{})}
	a.clip.desktop = c
	press(a, tcell.KeyEnter, tcell.KeyCtrlV)
	pending := a.clip.read
	press(a, tcell.KeyCtrlP)
	if !a.hidden || a.clip.target != nil || !errors.Is(take(t, pending).err, context.Canceled) {
		t.Fatal("clipboard did not cancel promptly on masking")
	}
	if !a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, 0)) {
		t.Fatal("exit blocked")
	}
}

func TestFailedCopyCannotPastePreviousClipboard(t *testing.T) {
	a, screen, _ := fixture(t, 100, 26)
	c := &delayedClipboard{data: "old", gate: make(chan struct{}), err: clipboard.ErrUnavailable}
	close(c.gate)
	a.clip.desktop = c
	press(a, tcell.KeyEnter)
	a.insert("new")
	press(a, tcell.KeyCtrlA, tcell.KeyCtrlC, tcell.KeyRight, tcell.KeyCtrlV)
	a.copied(take(t, a.clip.written))
	if a.clip.target != nil || a.clip.read != nil || a.draft().value != "new" || len(screen.GetClipboardData()) != 0 {
		t.Fatal("retried a copy after the selection changed or read old text")
	}
	press(a, tcell.KeyCtrlA, tcell.KeyCtrlC, tcell.KeyCtrlV)
	a.copied(take(t, a.clip.written))
	if string(screen.GetClipboardData()) != "new" || a.clip.timeout == nil || a.clip.read != nil {
		t.Fatal("failed to redirect both requests to the terminal")
	}
	clipboardEvent(a, "new")
	if a.clip.target != nil || a.hasSelection() || a.draft().value != "new" {
		t.Fatal("terminal fallback did not replace the selection")
	}
}

func TestBracketedPasteContinuesToConsumeKeysAfterRevocation(t *testing.T) {
	a, s, _ := fixture(t, 100, 26)
	press(a, tcell.KeyEnter)
	a.event(tcell.NewEventPaste(true))
	typeText(a, "data")
	a.apply(snapshot{status: model.Status{State: "logged_out"}})
	if a.event(tcell.NewEventKey(tcell.KeyCtrlC, 0, 0)) {
		t.Fatal("paste tail quit after logout")
	}
	press(a, tcell.KeyCtrlP, tcell.KeyCtrlV)
	a.event(tcell.NewEventPaste(false))
	if a.hidden || a.paste != nil || a.clip.target != nil || len(s.GetClipboardData()) > 0 {
		t.Fatal("paste tail executed a shortcut")
	}
}
