package tui

import (
	"context"
	"errors"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/service"
	"github.com/XelaJr/WhatsCLI/internal/store"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"github.com/gdamore/tcell/v2"
)

type testPhone struct {
	demo.Transport
	request func(context.Context, []model.Message) (map[string]*model.Media, error)
}

func (p *testPhone) RequestMedia(ctx context.Context, items []model.Message) (map[string]*model.Media, error) {
	return p.request(ctx, items)
}

// Run a text-only conversation through the encrypted store, service, normal
// viewport scheduling, and native renderer. Only the phone is simulated.
func TestPhoneRecoveryOnScroll(t *testing.T) {
	ctx := t.Context()
	st, err := store.Open(ctx, filepath.Join(testutil.PrivateDir(t), "profile.db"), [32]byte{1})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	f := demoAPI(t)
	var chat []model.Message
	data := map[string]*model.Media{}
	for _, m := range f.Batch.Messages {
		if m.ChatID != demo.PrimaryChat {
			continue
		}
		if m.Media != nil {
			data[m.ID] = m.Media
			m.Media = nil
			if m.Kind == "image" {
				m.Text = "[Imagen]"
			}
		}
		chat = append(chat, m)
	}
	if err := st.Apply(ctx, model.Batch{History: true, Messages: chat}); err != nil {
		t.Fatal(err)
	}
	var calls [][]string
	phone := &testPhone{request: func(ctx context.Context, items []model.Message) (map[string]*model.Media, error) {
		var ids []string
		found := map[string]*model.Media{}
		for _, m := range items {
			ids = append(ids, m.ID)
			found[m.ID] = data[m.ID]
		}
		calls = append(calls, ids)
		return found, ctx.Err()
	}}
	core := service.New(st)
	core.Attach(phone, model.Status{Linked: true, Synced: true, Online: true, State: "online"})
	s := simulation(t, 96, 23)
	a := newApp(s, core, Options{})
	a.ctx = ctx
	t.Cleanup(a.wg.Wait)
	tty := &testTTY{window: tcell.WindowSize{Width: 96, Height: 23, PixelWidth: 864, PixelHeight: 460}}
	a.p.graphics = &terminalGraphics{out: tty}
	refresh(t, a)
	press(a, tcell.KeyEnter)
	typeText(a, "borrador")
	a.draw()
	if a.recovery.after != nil || a.recovery.done != nil {
		t.Fatal("lookup before enabling photos")
	}
	press(a, tcell.KeyF2)
	a.draw()
	changes := core.Subscribe(ctx)
	recoverPage := func() {
		t.Helper()
		timer := a.recovery.after
		if timer == nil || !strings.Contains(painted(s), "Consultando móvil") {
			t.Fatal("missing recovery status", painted(s))
		}
		a.draw()
		if timer != a.recovery.after {
			t.Fatal("unrelated redraw reset the delay")
		}
		take(t, timer)
		a.startRecovery()
		if err := take(t, a.recovery.done); err != nil {
			t.Fatal(err)
		} else {
			a.finishRecovery(err)
		}
		take(t, changes)
		refresh(t, a)
		finishPreviews(t, a)
		finishTransfer(t, a)
		if a.recovery.after != nil || a.previews.busy || a.draft().value != "borrador" {
			t.Fatal("unneeded request or lost draft")
		}
	}
	recoverPage()
	if len(calls) != 1 || !slices.Equal(calls[0], []string{chat[len(chat)-2].ID, chat[len(chat)-3].ID}) || len(a.history.shown) != 2 {
		t.Fatal("wrong visible messages", calls)
	}
	a.scroll(1000)
	a.draw()
	recoverPage()
	if len(calls) != 2 || !slices.Equal(calls[1], []string{chat[0].ID}) || len(a.history.shown) != 1 || a.history.shown[0].id != chat[0].ID {
		t.Fatal("older photo not loaded on scroll", calls)
	}
	a.newest()
	a.draw()
	finishTransfer(t, a)
	if a.recovery.after != nil || len(a.history.shown) != 2 || len(calls) != 2 {
		t.Fatal("repeated a recovered request")
	}
}

type recoveryAPI struct {
	*fake
	request func(context.Context, []model.Message) error
}

func (f *recoveryAPI) RecoverMedia(ctx context.Context, items []model.Message) error {
	return f.request(ctx, items)
}

func phoneFixture(t *testing.T) (*app, tcell.SimulationScreen, *recoveryAPI) {
	t.Helper()
	a, s, f := fixture(t, 100, 23)
	f.status.Demo, a.status.Demo = false, false
	for i := range f.Batch.Messages {
		m := &f.Batch.Messages[i]
		if m.Media != nil {
			m.Media, m.MediaMissing = nil, true
		}
	}
	client := &recoveryAPI{fake: f}
	a.api = client
	a.want = all
	refresh(t, a)
	press(a, tcell.KeyF2)
	a.draw()
	return a, s, client
}

func TestPhoneRecoveryCancellation(t *testing.T) {
	for _, action := range []string{"photos off", "hide", "blur", "help", "chat", "scroll", "compact", "locked", "logout", "disconnect", "syncing"} {
		t.Run(action, func(t *testing.T) {
			a, s, client := phoneFixture(t)
			started := make(chan struct{})
			client.request = func(ctx context.Context, _ []model.Message) error {
				close(started)
				<-ctx.Done()
				return ctx.Err()
			}
			if a.recovery.after == nil {
				t.Fatal("expected staged request")
			}
			a.startRecovery()
			take(t, started)
			done := a.recovery.done
			switch action {
			case "photos off":
				press(a, tcell.KeyF2)
			case "hide":
				press(a, tcell.KeyCtrlP)
			case "blur":
				a.display.KeepVisible = true
				a.event(tcell.NewEventFocus(false))
			case "help":
				press(a, tcell.KeyF1)
			case "chat":
				press(a, tcell.KeyDown)
			case "scroll":
				a.scroll(17)
			case "compact":
				s.SetSize(60, 22)
			case "locked":
				a.apply(snapshot{status: a.status, fields: messages, query: a.messageQuery(), pageErr: model.ErrLocked})
			case "logout":
				a.apply(snapshot{status: model.Status{State: "logged_out"}})
			case "disconnect":
				a.status.Online = false
			case "syncing":
				a.status.Synced = false
			}
			a.draw()
			if !errors.Is(take(t, done), context.Canceled) || a.recovery.done != nil || a.previews.busy {
				t.Fatal("stale lookup retained")
			}
		})
	}
}

func TestPhoneRecoveryFailuresAndDebounce(t *testing.T) {
	a, s, client := phoneFixture(t)
	calls := 0
	client.request = func(ctx context.Context, items []model.Message) error {
		calls++
		if calls == 1 {
			return context.DeadlineExceeded
		}
		return model.ErrNotFound
	}
	// A timer becoming ready at the same time as a hide must not send.
	press(a, tcell.KeyCtrlP)
	a.startRecovery()
	if a.recovery.done != nil || a.recovery.after != nil {
		t.Fatal("started a hidden lookup")
	}
	press(a, tcell.KeyCtrlP)
	refresh(t, a)
	for i, label := range []string{"Móvil sin respuesta", "Sin copia"} {
		if a.recovery.after == nil {
			t.Fatal("missing timer")
		}
		a.startRecovery()
		a.finishRecovery(take(t, a.recovery.done))
		refresh(t, a)
		for range 5 {
			a.draw()
		}
		if !strings.Contains(painted(s), label) || calls != i+1 || a.recovery.after != nil {
			t.Fatal("missing failure label or repeated request", calls, painted(s))
		}
		a.event(tcell.NewEventFocus(false))
		a.draw()
		a.event(tcell.NewEventFocus(true))
		refresh(t, a)
		if a.recovery.after != nil {
			t.Fatal("focus caused another lookup")
		}
		press(a, tcell.KeyCtrlL)
		refresh(t, a)
	}
}
