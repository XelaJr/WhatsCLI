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
func (f *fake) LoadImage(ctx context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
	if m.Media == nil {
		return model.ImageData{}, model.ErrNotFound
	}
	if size == model.FullSize {
		data, err := (demo.Transport{}).DownloadImage(ctx, m.Media.Download)
		return model.ImageData{Bytes: data, Size: size}, err
	}
	return model.ImageData{Bytes: m.Media.Thumbnail, CanDownload: len(m.Media.Download) > 0}, ctx.Err()
}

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
	if a.composerText != "" || a.composerLines != nil || a.headerCache.rawID != "" || a.composerState.selectedID != "" {
		t.Fatal("render caches retained the draft or recipient after revocation")
	}
}

func TestPasteConsoleLineEndings(t *testing.T) {
	for _, lineBreak := range []string{"\r", "\n", "\r\n"} {
		for _, lines := range []int{1, 2} {
			t.Run(fmt.Sprintf("%q x %d", lineBreak, lines), func(t *testing.T) {
				a, _, f := fixture(t, 84, 20)
				press(a, tcell.KeyEnter)
				a.event(tcell.NewEventPaste(true))
				typeText(a, "uno")
				for _, c := range strings.Repeat(lineBreak, lines) {
					mod := tcell.ModNone
					if c == '\n' {
						mod = tcell.ModCtrl
					}
					a.event(tcell.NewEventKey(tcell.KeyEnter, 0, mod))
				}
				typeText(a, "dos")
				a.event(tcell.NewEventPaste(false))
				want := "uno" + strings.Repeat("\n", lines) + "dos"
				if got := a.draft().value; got != want || len(f.requests) != 0 {
					t.Fatalf("draft %q, want %q and no sends", got, want)
				}
			})
		}
	}
}

func TestPasteNeverExecutesShortcuts(t *testing.T) {
	a, s, f := fixture(t, 84, 20)
	press(a, tcell.KeyEnter)
	a.event(tcell.NewEventPaste(true))
	typeText(a, "hola\r\nmundo\t")
	press(a, tcell.KeyCtrlC, tcell.KeyCtrlP, tcell.KeyCtrlG, tcell.KeyCtrlR, tcell.KeyEsc, tcell.KeyF2, tcell.KeyF3)
	typeText(a, "prueba 👩‍💻")
	a.event(tcell.NewEventPaste(false))
	a.draw()
	const want = "hola\nmundo prueba 👩‍💻"
	if a.hidden || a.display != (model.Display{}) || a.focus != composer || a.draft().value != want || len(f.requests) != 0 {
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
	visible := func() string { return h.content(h.rows[len(h.rows)-1-h.scroll]) }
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

func TestSyncingPreservesDraftBeforeAndDuringSend(t *testing.T) {
	a, s, f := fixture(t, 86, 24)
	press(a, tcell.KeyEnter)
	typeText(a, "espera")
	a.status.Synced = false
	press(a, tcell.KeyEnter)
	a.draw()
	if len(f.requests) != 0 || a.draft().value != "espera" || !strings.Contains(painted(s), "Sincronizando") || !strings.Contains(painted(s), "borrador") {
		t.Fatal("sent before sync or lost draft")
	}
	a.status.Synced = true
	f.sendErr = model.ErrSyncing
	press(a, tcell.KeyEnter)
	a.sent(take(t, a.sends))
	if a.draft().value != "espera" || a.draft().issue != syncingNotice {
		t.Fatal("did not preserve draft after an asynchronous sync error")
	}
}

func TestReplyPreviewCannotResurrectDeletedText(t *testing.T) {
	a, s, _ := fixture(t, 100, 26)
	press(a, tcell.KeyEnter, tcell.KeyCtrlR, tcell.KeyEnter)
	a.draw()
	if a.draft().replyTo == "" || strings.Count(painted(s), "Quedamos") != 2 {
		t.Fatal("expected a reply with original preview")
	}
	replaced := slices.Clone(a.history.items)
	replaced[len(replaced)-1].Kind = "deleted"
	a.history.set(model.Messages{Items: replaced})
	a.draw()
	if strings.Contains(painted(s), "Quedamos") {
		t.Fatal("reply showed a deleted message")
	}
}

func TestReplyBannerUsesCurrentContactAndExpiry(t *testing.T) {
	a, s, f := fixture(t, 100, 26)
	press(a, tcell.KeyEnter, tcell.KeyCtrlR, tcell.KeyEnter)
	a.draw()
	for i := range f.Batch.Chats {
		if f.Batch.Chats[i].ID == a.selected.ID {
			f.Batch.Chats[i].Name = "Nombre nuevo"
		}
	}
	a.want = all
	refresh(t, a)
	if !strings.Contains(painted(s), "↳ Nombre nuevo  ¿Quedamos") {
		t.Fatal("reply kept the previous contact name")
	}
	for i := range f.Batch.Messages {
		if f.Batch.Messages[i].ID == a.draft().replyTo {
			f.Batch.Messages[i].ExpiresAt = time.Now().Unix() - 1
		}
	}
	a.want = all
	refresh(t, a)
	if view := painted(s); strings.Contains(view, "Quedamos") || !strings.Contains(view, "Mensaje caducado") {
		t.Fatal("reply displayed a message after learning it had expired")
	}
}

func TestOversizedPasteIsRejectedAtomically(t *testing.T) {
	a, _, _ := fixture(t, 80, 24)
	press(a, tcell.KeyEnter)
	typeText(a, "texto anterior")
	a.event(tcell.NewEventPaste(true))
	typeText(a, strings.Repeat("\r\n", model.MaxTextBytes/2+1))
	a.event(tcell.NewEventPaste(false))
	if a.draft().value != "texto anterior" || a.notice == "" {
		t.Fatal("paste was partially inserted after line ending normalization")
	}
}

type aliasAPI struct {
	*fake
	target model.Chat
}

func (f aliasAPI) Chat(context.Context, string) (model.Chat, error) { return f.target, nil }

func TestOffPageSelectionRequiresSameRecipient(t *testing.T) {
	a, s, f := fixture(t, 100, 26)
	press(a, tcell.KeyEnter)
	typeText(a, "borrador")
	original := a.selected
	f.Batch.Chats = f.Batch.Chats[1:]
	a.api = aliasAPI{f, original}
	a.want = all
	refresh(t, a)
	if a.selected.ID != original.ID || a.draft().value != "borrador" {
		t.Fatal("lost recipient that moved outside the page")
	}
	a.api = aliasAPI{f, model.Chat{ID: "987@lid", Name: original.Name}}
	a.want = all
	refresh(t, a)
	if a.focus != list || a.selected.ID != "" || strings.Contains(painted(s), "borrador") || !strings.Contains(a.notice, "identificador") {
		t.Fatal("continued to use a changed recipient")
	}
	press(a, tcell.KeyEnter)
	if len(f.requests) != 0 {
		t.Fatal("draft switched recipients")
	}
}

func TestSwitchesAcrossSidebarPages(t *testing.T) {
	a, s, _ := fixture(t, 78, 18)
	a.chats[0].next = "second"
	press(a, tcell.KeyEnd, tcell.KeyDown)
	if a.selected.ID != "" || a.chatQueries()[0].Cursor != "second" {
		t.Fatal("next page was not requested")
	}
	a.setChats([2]model.Chats{{Items: []model.Chat{{Name: "Otra página", ID: "101@lid"}}}, {}})
	a.draw()
	if !strings.Contains(painted(s), "Otra página") {
		t.Fatal("missing second page")
	}
	press(a, tcell.KeyUp)
	if a.chatQueries()[0].Cursor != "" || !a.selectLast {
		t.Fatal("wrong previous page")
	}
	refresh(t, a)
	if a.index() != len(a.chats[0].items)-1 {
		t.Fatal("going back did not select the edge of the page")
	}
}

func TestDoNotRevealStaleRepliesAfterUnmask(t *testing.T) {
	a, s, _ := fixture(t, 104, 26)
	before := snapshot{status: a.status, fields: all, chatQueries: a.chatQueries(), query: a.messageQuery()}
	press(a, tcell.KeyCtrlP, tcell.KeyCtrlP)
	a.apply(before)
	a.draw()
	if strings.Contains(painted(s), "Clara") || !a.revalidating {
		t.Fatal("used a read initiated before the mask")
	}
	refresh(t, a)
	if !strings.Contains(painted(s), "Clara") {
		t.Fatal("failed to restore after a fresh read")
	}
	a.apply(snapshot{status: a.status, generation: a.generation, fields: all, chatsErr: model.ErrUnlinked})
	a.draw()
	if strings.Contains(painted(s), "Clara") || a.interactive() {
		t.Fatal("exposed data when the session was revoked mid-read")
	}
}

func TestSendRecoveryRotatesKeyOnlyAfterRejection(t *testing.T) {
	original := composition{editor: editor{value: "texto", pos: 5}, replyTo: "mensaje", key: "tui-abc"}
	for _, err := range []error{
		model.ErrOffline, model.ErrSyncing, model.ErrForbidden, model.ErrInvalid,
		model.ErrNotFound, model.ErrLocked, model.ErrRejected,
	} {
		got := recoverSend(original, fmt.Errorf("wrapped: %w", err))
		if got.key != "" || got.value != original.value || got.replyTo != original.replyTo || got.issue == "" {
			t.Errorf("unexpected recovery after %v: %+v", err, got)
		}
	}
	for _, err := range []error{
		model.ErrUnknown, model.ErrUnlinked, model.ErrConflict, context.DeadlineExceeded,
		errors.New("network failure"), errors.Join(model.ErrUnknown, model.ErrOffline),
	} {
		got := recoverSend(original, err)
		if got.key != original.key || !strings.Contains(got.issue, "Comprueba") {
			t.Errorf("unsafe retry after %v: %+v", err, got)
		}
	}
}
