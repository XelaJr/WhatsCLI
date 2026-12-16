package tui

import (
	"context"
	"image"
	"os"
	"runtime"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/XelaJr/WhatsCLI/internal/photowindow"
	"github.com/gdamore/tcell/v2"
)

type photoOpener func(context.Context, *image.RGBA, bool) int

func localOpener(p *painter) photoOpener {
	if p.tty == nil || os.Getenv("NO_COLOR") != "" || p.protocol == kittyProtocol || !photowindow.Local() ||
		strings.EqualFold(os.Getenv("WHATSCLI_GRAPHICS"), "text") {
		return nil
	}
	return photowindow.Show
}

// Windows Terminal renders Sixel in virtual 10×20 cells, even on high DPI
// displays. Its graphics coordinates do not track physical screen pixels.
func (a *app) virtualPixels() bool {
	g := a.p.graphics
	return a.openPhoto != nil && g != nil && g.protocol == sixelProtocol &&
		(runtime.GOOS == "windows" || os.Getenv("WT_SESSION") != "")
}

type photoWindow struct {
	message model.Message
	cancel  context.CancelFunc
	done    chan int
}

func (a *app) closeWindow() {
	if a.window != nil {
		a.window.cancel()
		a.window = nil
	}
}

// Only an explicit enlargement can open a window. Keep checking the exact
// attachment while the viewer owns focus, including on expiry and logout.
func (a *app) syncWindow() {
	h := &a.history
	if a.openPhoto == nil {
		return
	}
	entry := h.previews[h.zoom]
	if !a.display.ShowMedia || !a.interactive() || a.hidden || a.help || !entry.ready() ||
		entry.message.ChatID != a.selected.ID ||
		(entry.message.ExpiresAt > 0 && entry.message.ExpiresAt <= time.Now().Unix()) {
		a.closeWindow()
		return
	}
	if a.window != nil {
		if !sameImage(entry.message, a.window.message) {
			a.closeWindow()
		}
		return
	}
	d := &h.detail
	if d.copyOnReturn {
		// The separate viewer never gets clipboard access. Wait until
		// the terminal regains focus and refreshes the conversation.
		if a.active() && !a.layout.tooSmall {
			a.copySelectedImage()
			h.zoomTo("")
		}
		return
	}
	if !a.active() || a.layout.tooSmall || d.full == nil || d.full.pixels == nil ||
		d.windowFailed || a.p.graphics != nil && !d.windowRequested {
		return
	}
	ctx, cancel := context.WithCancel(a.ctx)
	w := &photoWindow{message: entry.message, cancel: cancel, done: make(chan int, 1)}
	a.window = w
	show, pic, actual := a.openPhoto, d.full.pixels, d.actual
	a.wg.Go(func() { w.done <- show(ctx, pic, actual) })
}

func (a *app) finishWindow(result int) {
	a.closeWindow()
	h := &a.history
	switch result {
	case photowindow.Copy:
		h.detail.copyOnReturn = true
		h.detail.waitFocus = a.blurred
	case photowindow.Previous, photowindow.Next:
		step := 1
		if result == photowindow.Previous {
			step = -1
		}
		h.stepImage(step)
		h.detail.windowRequested = true
		h.detail.waitFocus = a.blurred
	case photowindow.Failed:
		// Keep the in-terminal viewer available on a headless desktop.
		h.detail.windowFailed = true
	case photowindow.Mask:
		a.hidden = true
		a.localImage = nil
		a.clearPreviews()
	case photowindow.HideMedia:
		if a.display.ShowMedia {
			a.toggleDisplay(tcell.KeyF2)
		}
	default:
		h.zoomTo("")
	}
	if a.maskOnBlur() {
		a.reveal()
	}
}
