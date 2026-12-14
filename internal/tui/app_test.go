package tui

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

// All fixtures are local and fictional. No test initializes a transport.
type fake struct {
	model.Batch
	status   model.Status
	sendErr  error
	change   chan struct{}
	requests chan model.SendRequest
	reads    chan string
	gate     chan struct{}
}

func demoAPI(t testing.TB) *fake {
	t.Helper()
	f := &fake{
		status:   demo.Status(),
		requests: make(chan model.SendRequest, 10),
		reads:    make(chan string, 10), change: make(chan struct{}, 1),
	}
	if err := demo.Seed(t.Context(), f, time.Now()); err != nil {
		t.Fatal(err)
	}
	return f
}

func (f *fake) Apply(_ context.Context, b model.Batch) error { f.Batch = b; return nil }
func (f *fake) SetStatus(s model.Status)                     { f.status = s }
func (f *fake) Status(context.Context) (model.Status, error) { return f.status, nil }
func (f *fake) Subscribe(context.Context) <-chan struct{}    { return f.change }
func (f *fake) Chats(_ context.Context, q model.ChatQuery) (model.Chats, error) {
	var out model.Chats
	for _, c := range f.Batch.Chats {
		if c.Group == (q.Filter == "group") && strings.Contains(strings.ToLower(c.Name), strings.ToLower(q.Query)) {
			out.Items = append(out.Items, c)
		}
	}
	return out, nil
}
func (f *fake) Messages(_ context.Context, q model.MessageQuery) (model.Messages, error) {
	var out model.Messages
	for _, m := range f.Batch.Messages {
		if m.ChatID == q.ChatID && strings.Contains(strings.ToLower(m.Text), strings.ToLower(q.Query)) {
			out.Items = append(out.Items, m)
		}
	}
	return out, nil
}
func (f *fake) Send(ctx context.Context, q model.SendRequest) (model.Message, error) {
	f.requests <- q
	if f.gate != nil {
		select {
		case <-ctx.Done():
			return model.Message{}, ctx.Err()
		case <-f.gate:
		}
	}
	return model.Message{}, f.sendErr
}
func (f *fake) MarkRead(_ context.Context, id string) error { f.reads <- id; return nil }

func simulation(t testing.TB, width, height int) tcell.SimulationScreen {
	t.Helper()
	s := tcell.NewSimulationScreen("UTF-8")
	if err := s.Init(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Fini)
	s.SetSize(width, height)
	return s
}

func fixture(t testing.TB, w, h int) (*app, tcell.SimulationScreen, *fake) {
	t.Helper()
	s, f := simulation(t, w, h), demoAPI(t)
	a := newApp(s, f, Options{Version: "test"})
	a.ctx = t.Context()
	t.Cleanup(a.wg.Wait)
	refresh(t, a)
	return a, s, f
}

func take[T any](t testing.TB, ch <-chan T) T {
	t.Helper()
	select {
	case item := <-ch:
		return item
	case <-time.After(3 * time.Second):
		t.Fatal("event timed out")
	}
	panic("unreachable")
}

func refresh(t testing.TB, a *app) {
	t.Helper()
	for a.want != 0 {
		a.fetch()
		s := take(t, a.reads)
		a.reading = false
		a.apply(s)
	}
	a.draw()
}

func painted(s tcell.Screen) string {
	var out strings.Builder
	w, h := s.Size()
	for y := range h {
		for x := 0; x < w; {
			glyph, _, width := s.Get(x, y)
			out.WriteString(glyph)
			x += max(1, width)
		}
		out.WriteRune('\n')
	}
	return out.String()
}

func press(a *app, keys ...tcell.Key) {
	for _, key := range keys {
		a.event(tcell.NewEventKey(key, 0, tcell.ModNone))
	}
}
func typeText(a *app, text string) {
	for _, r := range text {
		a.event(tcell.NewEventKey(tcell.KeyRune, r, tcell.ModNone))
	}
}

func TestSimulatedDesktop(t *testing.T) {
	a, s, f := fixture(t, 104, 26)
	view := painted(s)
	t.Log("\n" + view)
	for _, want := range []string{"WhatsCLI", "Demo", "Chats", "Grupos", "Clara", "+12025550101", "Llevo algo", "Intro", "Ocultar"} {
		if !strings.Contains(view, want) {
			t.Errorf("missing %q", want)
		}
	}
	a.markVisible()
	if a.marking != "" {
		t.Fatal("preview was marked read")
	}
	press(a, tcell.KeyEnter)
	a.draw()
	if _, _, ok := s.GetCursor(); !ok {
		t.Fatal("missing composer caret")
	}
	a.markVisible()
	if got := take(t, f.reads); got != demo.PrimaryChat {
		t.Fatalf("marked wrong chat %q", got)
	}
	a.marked(take(t, a.marks))
	if a.selected.Unread != 0 {
		t.Fatal("counter not cleared")
	}
	press(a, tcell.KeyF1)
	a.draw()
	if !strings.Contains(painted(s), "Ctrl+J") {
		t.Fatal("help not shown")
	}
	press(a, tcell.KeyEsc)
	refresh(t, a)
	press(a, tcell.KeyEsc, tcell.KeyCtrlG)
	a.draw()
	if !a.selected.Group || !strings.Contains(painted(s), "Club de montaña") {
		t.Fatal("group selection failed")
	}
	row := a.layout.sections[0].start + 1
	a.event(tcell.NewEventMouse(5, row, tcell.Button1, tcell.ModNone))
	if a.focus != composer || a.selected.Name != "Diego Soto" {
		t.Fatal("wrong mouse target")
	}
}

func TestPrivateScreenAndRevocation(t *testing.T) {
	a, s, f := fixture(t, 100, 24)
	press(a, tcell.KeyEnter)
	typeText(a, "borrador personal")
	press(a, tcell.KeyCtrlP)
	a.draw()
	a.markVisible()
	hidden := painted(s)
	if strings.Contains(hidden, "Clara") || strings.Contains(hidden, "Whats") || strings.Contains(hidden, "personal") || a.marking != "" {
		t.Fatal("privacy mode exposes content or marks read")
	}
	if _, _, visible := s.GetCursor(); visible {
		t.Fatal("cursor left visible")
	}
	press(a, tcell.KeyEnter)
	typeText(a, "otra cosa")
	press(a, tcell.KeyCtrlP)
	a.draw()
	if strings.Contains(painted(s), "personal") || len(f.requests) != 0 {
		t.Fatal("stale data exposed or hidden keystrokes dispatched")
	}
	refresh(t, a)
	if !strings.Contains(painted(s), "borrador personal") {
		t.Fatal("draft lost")
	}
	a.event(tcell.NewEventFocus(false))
	a.draw()
	a.markVisible()
	if strings.TrimSpace(painted(s)) != "" || a.marking != "" {
		t.Fatal("blur shows data or marks as read")
	}
	f.status = model.Status{State: "logged_out", Detail: "Se ha cerrado la sesión."}
	a.event(tcell.NewEventFocus(true))
	refresh(t, a)
	if a.selected.ID != "" || len(a.drafts) != 0 || strings.Contains(painted(s), "Clara") {
		t.Fatal("data left visible after revocation")
	}
}

func TestPasteNeverExecutesShortcuts(t *testing.T) {
	a, s, f := fixture(t, 84, 20)
	press(a, tcell.KeyEnter)
	a.event(tcell.NewEventPaste(true))
	typeText(a, "hola\r\nmundo\t")
	press(a, tcell.KeyCtrlC, tcell.KeyCtrlP, tcell.KeyCtrlG, tcell.KeyCtrlR, tcell.KeyEsc)
	typeText(a, "prueba 👩‍💻")
	a.event(tcell.NewEventPaste(false))
	a.draw()
	const want = "hola\nmundo prueba 👩‍💻"
	if a.hidden || a.focus != composer || a.draft().value != want || len(f.requests) != 0 {
		t.Fatalf("bad paste %q", a.draft().value)
	}
	press(a, tcell.KeyEnter)
	if got := take(t, f.requests); got.Text != want || got.ChatID != demo.PrimaryChat || got.Key == "" {
		t.Fatalf("bad submit %+v", got)
	}
	a.sent(take(t, a.sends))
	if a.draft().value != "" || a.draft().pending || s.GetTitle() != "" || len(s.GetClipboardData()) != 0 {
		t.Fatal("submission leaked outside the terminal or stayed pending")
	}
	before := a.draft().value
	a.insert(strings.Repeat("x", model.MaxTextBytes+1))
	if a.draft().value != before {
		t.Fatal("oversized paste changed draft")
	}
}

func TestDraftsAndSelectionSurviveResortAndStaleResults(t *testing.T) {
	a, s, f := fixture(t, 82, 24)
	press(a, tcell.KeyEnter)
	typeText(a, "para Clara")
	old := snapshot{status: f.status, fields: messages, query: a.messageQuery(), page: model.Messages{Items: []model.Message{{Text: "wrong chat"}}}}
	press(a, tcell.KeyEsc, tcell.KeyDown, tcell.KeyEnter)
	typeText(a, "para Diego")
	a.apply(old)
	a.draw()
	if strings.Contains(painted(s), "wrong chat") || a.draft().value != "para Diego" {
		t.Fatal("stale result contaminated a different chat")
	}
	slices.Reverse(f.Batch.Chats)
	a.want = all
	refresh(t, a)
	if a.selected.Name != "Diego Soto" || a.draft().value != "para Diego" {
		t.Fatal("refresh changed recipient or draft")
	}
	a.choose(0, len(a.chats[0].items)-1)
	if a.draft().value != "para Clara" {
		t.Fatal("lost original draft")
	}
}

func TestUnknownSendDoesNotDuplicateOrEatKeystrokes(t *testing.T) {
	a, _, f := fixture(t, 100, 28)
	f.sendErr = model.ErrUnknown
	press(a, tcell.KeyEnter)
	typeText(a, "texto 1")
	press(a, tcell.KeyEnter, tcell.KeyEnter)
	first := take(t, f.requests)
	typeText(a, "texto 2")
	a.sent(take(t, a.sends))
	if a.draft().value != "texto 2" || len(a.draft().unsent) != 1 {
		t.Fatal("newer input or failed send dropped")
	}
	press(a, tcell.KeyCtrlY)
	if a.draft().value != "texto 1" || !strings.Contains(a.draft().issue, "Comprueba") {
		t.Fatal("no recovery warning")
	}
	press(a, tcell.KeyEnter)
	retry := take(t, f.requests)
	if first != retry {
		t.Fatalf("retry changed request: %+v -> %+v", first, retry)
	}
	a.sent(take(t, a.sends))
	press(a, tcell.KeyCtrlY)
	if a.draft().value != "texto 2" {
		t.Fatal("newer text lost during retry")
	}
}

func TestReadOnly(t *testing.T) {
	a, s, f := fixture(t, 80, 24)
	a.opts.ReadOnly = true
	press(a, tcell.KeyEnter, tcell.KeyCtrlR)
	typeText(a, "hola")
	press(a, tcell.KeyEnter)
	a.draw()
	a.markVisible()
	a.wg.Wait()
	if len(f.requests)+len(f.reads) != 0 || !strings.Contains(painted(s), "Solo lectura") {
		t.Fatal("read-only view allowed changes")
	}
	if _, _, visible := s.GetCursor(); visible {
		t.Fatal("read-only mode has text cursor")
	}
}

func TestSearchAndReply(t *testing.T) {
	a, s, f := fixture(t, 94, 25)
	typeText(a, "/Diego")
	press(a, tcell.KeyEnter)
	refresh(t, a)
	if a.selected.Name != "Diego Soto" || a.focus != composer {
		t.Fatalf("search result %q, focus %v", a.selected.Name, a.focus)
	}
	press(a, tcell.KeyCtrlF)
	typeText(a, "libro")
	press(a, tcell.KeyEnter)
	refresh(t, a)
	if len(a.history.items) != 1 || !strings.Contains(painted(s), "libro") {
		t.Fatal("message search failed")
	}
	want := a.history.items[0].ID
	press(a, tcell.KeyCtrlR, tcell.KeyEnter)
	refresh(t, a)
	if a.draft().replyTo != want || a.focus != composer {
		t.Fatal("wrong reply target")
	}
	typeText(a, "respuesta")
	press(a, tcell.KeyEnter)
	if req := take(t, f.requests); req.ReplyTo != want || req.ChatID != a.selected.ID {
		t.Fatal("reply submitted to wrong target")
	}
	a.sent(take(t, a.sends))
}

func TestPagedHistoryAndAnchor(t *testing.T) {
	a, _, _ := fixture(t, 88, 22)
	page := model.Messages{Next: "a"}
	for i := range 100 {
		page.Items = append(page.Items, model.Message{ID: fmt.Sprint(i), Text: fmt.Sprintf("mensaje %d", i), Timestamp: 1770000000})
	}
	a.history.set(page)
	a.draw()
	press(a, tcell.KeyPgUp)
	a.draw()
	h := &a.history
	visible := func() string { return h.rows[len(h.rows)-1-h.scroll].text }
	before := visible()
	page.Items = append(slices.Clone(page.Items[1:]), model.Message{ID: "new", Text: "nuevo", Timestamp: 1770000100})
	h.set(page)
	a.draw()
	if visible() != before {
		t.Fatalf("new message moved scrolled view from %q to %q", before, visible())
	}
	for range 20 {
		press(a, tcell.KeyPgUp)
	}
	if h.current() != "a" || !h.loading {
		t.Fatal("older page was not requested")
	}
	h.set(model.Messages{Items: []model.Message{{ID: "old", Text: "antiguo"}}})
	a.draw()
	press(a, tcell.KeyPgDn)
	if h.current() != "" || !h.loading {
		t.Fatal("newer page was not requested")
	}
}

// A screen hook delivers a snapshot only after the event loop finishes a
// frame. Tests never inspect mutable state from the loop's goroutine.
type watchScreen struct {
	tcell.SimulationScreen
	frames chan string
}

func (w watchScreen) Show() {
	w.SimulationScreen.Show()
	w.frames <- painted(w)
}

func TestEventLoopRemainsResponsiveDuringSendAndClosesOnDisconnect(t *testing.T) {
	f, s := demoAPI(t), watchScreen{simulation(t, 96, 26), make(chan string, 32)}
	f.gate = make(chan struct{})
	a := newApp(s, f, Options{})
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	finished := make(chan error, 1)
	go func() { finished <- a.run(ctx) }()
	for !strings.Contains(take(t, s.frames), "Quedamos") {
	}
	s.InjectKey(tcell.KeyEnter, 0, 0)
	s.InjectKey(tcell.KeyRune, 'x', 0)
	s.InjectKey(tcell.KeyEnter, 0, 0)
	if take(t, f.requests).Text != "x" {
		t.Fatal("bad send")
	}
	s.InjectKey(tcell.KeyCtrlP, 0, 0)
	for !strings.Contains(take(t, s.frames), "para volver") {
	}
	close(f.change)
	if err := take(t, finished); !errors.Is(err, model.ErrOffline) {
		t.Fatalf("expected offline, got %v", err)
	}
	if strings.Contains(painted(s), "Clara") {
		t.Fatal("contents still displayed after subscriber was closed")
	}
}
