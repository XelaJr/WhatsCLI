// Package tui provides the full-screen WhatsCLI client. Its event loop owns
// all presentation state. Reads, writes and local read marks never block input.
package tui

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type Options struct {
	LoginOnly bool
	ReadOnly  bool
	Version   string
	Display   model.DisplayStore
}

// Run uses the terminal's alternate screen. Only an explicit copy action
// writes to the clipboard. The QR is never selectable.
func Run(ctx context.Context, api model.API, opts Options) error {
	screen, err := newTerminalScreen()
	if err != nil {
		return errors.New("no se pudo abrir la terminal interactiva")
	}
	if err = screen.Init(); err != nil {
		return errors.New("no se pudo iniciar la terminal interactiva")
	}
	defer screen.Fini()
	screen.EnablePaste()
	screen.EnableMouse(tcell.MouseDragEvents)
	screen.EnableFocus()
	screen.SetCursorStyle(tcell.CursorStyleSteadyBar)
	a := newApp(screen, api, opts)
	if !opts.LoginOnly && clipboard.Local() {
		session, stop := context.WithCancel(ctx)
		defer stop()
		a.clip.desktop = clipboard.System{Session: session}
	}
	return a.run(ctx)
}

type focus int

const (
	list focus = iota
	composer
	findChat
	findText
	selectReply
)

type cursor struct {
	trail []string
	next  string
}

func (c cursor) current() string {
	if len(c.trail) > 0 {
		return c.trail[len(c.trail)-1]
	}
	return ""
}

func (c *cursor) page(older bool) bool {
	if older && c.next != "" {
		c.trail = append(c.trail, c.next)
	} else if !older && len(c.trail) > 0 {
		c.trail = c.trail[:len(c.trail)-1]
	} else {
		return false
	}
	c.next = ""
	return true
}

type chatPage struct {
	cursor
	items []model.Chat
	top   int
}

// chatView is discarded in its entirety on logout or revocation before the
// application can show the pairing screen for a different account.
type chatView struct {
	viewCache
	focus          focus
	chats          [2]chatPage
	chatsRev       uint64
	search         editor
	selected       model.Chat
	selectedIdx    int
	group          int
	selectLast     bool
	openWhenLoaded bool
	history        timeline
	drafts         map[string]*draft
	localImage     []byte // one explicit copy for sessions without a desktop
	drag           textDrag
	previewCache   previewCache
}

type viewCache struct {
	composerLines []line
	composerText  string
	composerWidth int
	composerStart int
	composerState composerFastState
	headerCache   headerCache
}

type composerFastState struct {
	valid          bool
	width, height  int
	screen         tcell.Screen
	graphics       *terminalGraphics
	focus          focus
	selectedID     string
	selectedName   string
	selectedGroup  bool
	selectedUnread int
	selectedTS     int64
	group          int
	status         model.Status
	display        model.Display
	notice         string
	noticeStyle    styleID
	historyRev     uint64
	historyScroll  int
	historyLen     int
	historyRows    int
	historyLoading bool
	historyZoom    string
	previewCount   int
	chatsRev       uint64
	chats0Len      int
	chats1Len      int
	chats0Top      int
	chats1Top      int
	replyTo        string
	replyAt        int64
	replyExpiry    int64
	dPending       bool
	dIssue         string
	dUnsentLen     int
	dHadValue      bool
	dSelecting     bool
	photos         draftPhotos
	inputY         int
	inputRows      int
	inputWidth     int
	bodyRows       int
	dayEnd         int64
	historyExpires int64
}

type headerCache struct {
	rawID, rawName string
	cleanName      string
	cleanID        string
}

type app struct {
	chatView
	display                     model.Display
	saveDisplay                 chan model.Display
	saveFailed                  chan model.Display
	previews                    previewLoader
	window                      *photoWindow
	openPhoto                   photoOpener
	recovery                    mediaRecovery
	opts                        Options
	p                           *painter
	api                         model.API
	status                      model.Status
	qr                          [][]bool
	hidden, blurred, help, sync bool
	revalidating                bool
	generation                  uint64
	helpTop                     int
	layout                      layout
	dayStart, dayEnd, yestStart int64
	paste                       *paste
	clip                        clipboardState
	notice                      string
	noticeStyle                 styleID

	searchFields                               fields
	noticeUntil, refreshAt, searchAt, expiryAt <-chan time.Time
	loginDone, loginTimeout                    <-chan time.Time

	ctx        context.Context
	wg         sync.WaitGroup
	want       fields
	reading    bool
	reads      chan snapshot
	sends      chan sendResult
	marks      chan markResult
	marking    string
	markFailed string
}

func newApp(screen tcell.Screen, api model.API, opts Options) *app {
	source, _ := api.(model.ImageSource)
	p := newPainter(screen)
	return &app{
		p: p, api: api, opts: opts, openPhoto: localOpener(p),
		clip:     clipboardState{readSlot: make(chan struct{}, 1)},
		previews: previewLoader{source: source},
		status:   model.Status{State: "loading"},
		reads:    make(chan snapshot, 1), sends: make(chan sendResult, 1),
		marks: make(chan markResult, 1), want: all,
	}
}

func (a *app) interactive() bool {
	return !a.opts.LoginOnly && (a.status.Linked || a.status.Demo) && a.status.State != "logged_out"
}

// Pairing codes are always masked on blur, even if the linked user's
// preference allows leaving conversations visible.
func (a *app) maskOnBlur() bool { return !a.display.KeepVisible || !a.interactive() }

func (a *app) obscured() bool {
	return a.hidden || (a.blurred && a.maskOnBlur()) || a.help || a.window != nil
}

// An inactive, visible pane can refresh, but never consumes input or marks
// messages as read. The image viewer also leaves drafts and counters alone.
func (a *app) active() bool     { return !a.blurred && !a.obscured() && !a.revalidating }
func (a *app) chatActive() bool { return a.active() && a.history.zoom == "" }

// A chat could be locked or deleted while the terminal was hidden. Keep a
// privacy curtain until a fresh snapshot is available, even if a previous
// read was still in flight when the user came back.
func (a *app) reveal() {
	if !a.obscured() {
		a.generation++
		a.revalidating = true
		a.want = all
	}
}

func (a *app) notify(text string) {
	a.notice, a.noticeStyle = text, a.p.warning
	a.noticeUntil = time.After(5 * time.Second)
}

func (a *app) onExit() error {
	if a.opts.LoginOnly && !a.status.Online {
		if a.status.State == "error" || a.status.State == "logged_out" {
			return model.ErrUnlinked
		}
		return context.Canceled
	}
	return nil
}

func (a *app) run(parent context.Context) error {
	ctx, cancel := context.WithCancel(parent)
	a.ctx = ctx
	a.initDisplay()
	defer func() {
		cancel()
		// A send may take an instant to settle. Blank the alternate screen
		// immediately, before waiting for the worker goroutines to stop.
		if g := a.p.graphics; g != nil {
			g.keepHidden = false
		}
		a.p.begin()
		a.p.show(false)
		if g := a.p.graphics; g != nil {
			g.workers.Wait()
		}
		if a.saveDisplay != nil {
			close(a.saveDisplay)
		}
		a.wg.Wait()
	}()

	events := make(chan tcell.Event, 128)
	a.wg.Go(func() { a.p.screen.ChannelEvents(events, ctx.Done()) })
	changes := a.api.Subscribe(ctx)
	ready := make(chan struct{})
	close(ready)
	draw := true
	for {
		if a.want != 0 && !a.reading {
			a.fetch()
		}
		if draw {
			a.draw()
			a.markVisible()
			draw = false
		}
		var morePixels <-chan struct{}
		var strips <-chan []byte
		var windowDone <-chan int
		if a.window != nil {
			windowDone = a.window.done
		}
		// Prefer any queued keystrokes or focus changes over another
		// burst, especially when the terminal is on a slow connection.
		if g := a.p.graphics; g != nil && len(events) == 0 {
			if g.upload != nil {
				morePixels = ready
			}
			if g.render != nil {
				strips = g.render.strips
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case result := <-windowDone:
			a.finishWindow(result)
			draw = true
		case report := <-a.p.reports:
			a.terminalReport(report)
			draw = true
		case data, ok := <-strips:
			if err := a.p.graphics.drawStrip(data, ok); err != nil {
				return err
			}
			draw = !ok
		case <-morePixels:
			if err := a.p.graphics.advanceBatch(); err != nil {
				return err
			}
			draw = a.p.graphics.upload == nil
		case ev, ok := <-events:
			if !ok {
				return a.onExit()
			}
			// A bracketed paste or a repeated arrow key may deliver hundreds of
			// events. Apply the whole available batch before the next redraw.
			for n := len(events); ; n-- {
				if a.event(ev) {
					return a.onExit()
				}
				if n == 0 {
					break
				}
				ev = <-events
			}
			draw = a.paste == nil || !a.chatActive()
		case _, ok := <-changes:
			if !ok {
				if ctx.Err() != nil {
					return ctx.Err()
				}
				return model.ErrOffline
			}
			// A history transfer arrives in multiple batches, often after
			// the first "synced" event. Require a short idle period; back off
			// during initial sync so UI reads don't fight bulk ingestion.
			a.loginDone = nil
			if a.refreshAt == nil {
				delay := 40 * time.Millisecond
				if !a.status.Synced && !a.status.Demo {
					delay = 150 * time.Millisecond
				}
				a.refreshAt = time.After(delay)
			}
		case <-a.refreshAt:
			a.refreshAt = nil
			a.want |= all
		case <-a.searchAt:
			a.searchAt = nil
			if a.searchFields != 0 {
				a.want |= a.searchFields
				a.searchFields = 0
			} else {
				a.want |= all
			}
		case s := <-a.reads:
			a.reading = false
			if a.apply(s) {
				draw = true
			}
		case result := <-a.sends:
			a.sent(result)
			draw = true
		case result := <-a.clip.written:
			a.copied(result)
			draw = true
		case result := <-a.clip.read:
			a.clipboardReady(result)
			draw = true
		case <-a.clip.timeout:
			a.clipboardReady(clipboardResult{err: context.DeadlineExceeded})
			draw = true
		case <-a.drag.after:
			a.scrollDrag()
			draw = true
		case result := <-a.marks:
			if a.marked(result) {
				draw = true
			}
		case result := <-a.previews.done:
			if a.previewReady(result) {
				draw = true
			}
			// Drain any other concurrently finished previews into one frame.
			for len(a.previews.done) > 0 {
				if a.previewReady(<-a.previews.done) {
					draw = true
				}
			}
		case <-a.recovery.after:
			a.startRecovery()
		case err := <-a.recovery.done:
			a.finishRecovery(err)
			// A successful lookup refreshes the page before changing the
			// label. Only report missing copies after reading the new rows.
			draw = err != nil
		case failed := <-a.saveFailed:
			if failed == a.display {
				a.notify("No se pudo guardar el ajuste. Solo se aplica a esta ventana.")
				draw = true
			}
		case <-a.noticeUntil:
			a.notice, a.noticeUntil = "", nil
			draw = true
		case <-a.expiryAt:
			a.expiryAt = nil
			a.history.invalidate()
			a.want |= all
			draw = true
		case <-a.loginDone:
			return nil
		case <-a.loginTimeout:
			return nil
		}
	}
}
