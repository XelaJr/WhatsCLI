package tui

import (
	"context"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type desktopClipboard interface {
	Read(context.Context, int) (string, error)
	Write(context.Context, string) error
}

type clipboardResult struct {
	text                  string
	err                   error
	photo                 *draftPhoto
	imagePaste, imageCopy bool
	png                   []byte
}

type clipboardState struct {
	desktop    desktopClipboard
	written    <-chan clipboardResult
	read       <-chan clipboardResult
	cancel     context.CancelFunc
	target     *pasteTarget
	asked      time.Time
	timeout    <-chan time.Time
	readSlot   chan struct{}
	imageOnly  bool
	copyTarget *model.Message
	stopCopy   context.CancelFunc
}

// A desktop read can finish after a focus change or after recovery of a
// failed send. Never insert into a different draft, selection or caret.
type pasteTarget struct {
	focus      focus
	chatID     string
	generation uint64
	field      editor
	photos     draftPhotos
}

func (a *app) pasteTarget() (pasteTarget, bool) {
	if !a.chatActive() || !a.interactive() || a.layout.tooSmall ||
		a.focus == selectReply || a.focus == composer && (a.opts.ReadOnly || a.selected.ID == "") {
		return pasteTarget{}, false
	}
	t := pasteTarget{focus: a.focus, generation: a.generation}
	// A chat filter can receive new results while waiting for the
	// clipboard. Only the composer and message search belong to a chat.
	if a.focus == composer || a.focus == findText {
		t.chatID = a.selected.ID
	}
	if e := a.focusedEditor(); e != nil {
		t.field = *e
		t.field.left = 0 // reflow is not an edit
		if a.focus == composer {
			t.photos = a.drafts[a.selected.ID].photos
		}
	}
	return t, true
}

func (a *app) acceptPaste(target pasteTarget, text string, err error) {
	if now, ok := a.pasteTarget(); !ok || now != target {
		return
	}
	switch {
	case errors.Is(err, clipboard.ErrTooLarge), len(text) > model.MaxTextBytes:
		a.notify("El texto pegado supera los 16 KiB. No se ha añadido.")
	case errors.Is(err, clipboard.ErrNoText), err == nil && (text == "" || !utf8.ValidString(text)):
		a.notify("No hay texto en el portapapeles.")
	case err != nil:
		a.notify("Prueba Ctrl+Mayús+V o ⌘V para pegar desde la terminal.")
	default:
		a.history.selection = textRange{}
		if a.focus == list {
			a.focus = findChat
		}
		a.insert(text)
	}
}

// Some terminals deliver modified letters (CSI-u), others send a single
// control byte. Never treat AltGr text as a shortcut.
func clipboardKey(ev *tcell.EventKey) tcell.Key {
	k, mod := ev.Key(), ev.Modifiers()
	switch {
	case k == tcell.KeyInsert && mod == tcell.ModCtrl:
		return tcell.KeyCtrlC
	case k == tcell.KeyInsert && mod == tcell.ModShift:
		return tcell.KeyCtrlV
	case k == tcell.KeyRune && mod&(tcell.ModCtrl|tcell.ModMeta) != 0 && mod&tcell.ModAlt == 0:
		switch ev.Rune() {
		case 'c', 'C':
			return tcell.KeyCtrlC
		case 'v', 'V':
			return tcell.KeyCtrlV
		case 'a', 'A':
			return tcell.KeyCtrlA
		}
	}
	return k
}

const (
	desktopTimeout         = 2 * time.Second
	terminalTimeout        = 4 * time.Second
	maxClipboardImageBytes = 50 << 20
)

func (a *app) copySelection() {
	text := a.selectedText()
	if text == "" {
		a.notify("Ese texto ya no está disponible.")
		return
	}
	c := &a.clip
	if c.written != nil {
		a.notify("Hay una copia en curso.")
		return
	}
	a.localImage = nil
	if c.desktop == nil {
		a.terminalCopy(text)
		return
	}
	done := make(chan clipboardResult, 1)
	c.written = done
	desktop := c.desktop
	a.wg.Go(func() {
		ctx, cancel := context.WithTimeout(a.ctx, desktopTimeout)
		defer cancel()
		done <- clipboardResult{text: text, err: desktop.Write(ctx, text)}
	})
}

func (a *app) terminalCopy(text string) {
	// OSC 52 has no acknowledgement. Don't claim that the terminal
	// accepted a write or change any of its permission settings.
	a.p.screen.SetClipboard([]byte(text))
	a.clipNotice("Copia solicitada a la terminal.")
}

func (a *app) clipNotice(message string) {
	a.notice, a.noticeStyle = message, a.p.accent
	a.noticeUntil = time.After(1500 * time.Millisecond)
}

func (a *app) copied(r clipboardResult) {
	if r.imageCopy && a.finishImageCopy(r) {
		return
	}
	a.clip.written = nil
	if !a.active() || (!r.imageCopy && a.history.zoom != "") || !a.interactive() || a.layout.tooSmall {
		a.clip.stopRead()
		return
	}
	if r.imageCopy {
		if r.err != nil {
			a.clip.stopRead()
			switch {
			case errors.Is(r.err, clipboard.ErrTooLarge):
				a.notify("Imagen demasiado grande para copiar.")
			case !errors.Is(r.err, context.Canceled):
				a.notify("No se pudo copiar la imagen completa.")
			}
			return
		}
		a.clipNotice("Imagen copiada.")
		if a.clip.target != nil {
			a.readClipboard()
		}
		return
	}
	if r.err != nil {
		// If the original selection disappeared, don't re-export its text
		// or paste an older value after a failed write.
		if a.selectedText() != r.text {
			a.clip.stopRead()
			a.notify("No se pudo copiar. Vuelve a seleccionar el texto.")
			return
		}
		a.terminalCopy(r.text)
		if a.clip.target != nil && !a.clip.imageOnly {
			a.requestTerminalPaste()
		} else {
			a.clip.stopRead()
		}
		return
	}
	a.clipNotice("Texto copiado.")
	if a.clip.target != nil {
		a.readClipboard()
	}
}

func (a *app) requestPaste(imageOnly bool) {
	target, ok := a.pasteTarget()
	if !ok || a.clip.target != nil || imageOnly && target.focus != composer {
		return
	}
	a.clip.imageOnly = imageOnly
	a.clip.target = &target
	// A quick Ctrl+C, Ctrl+V must not paste the previous clipboard.
	if a.clip.written == nil {
		a.readClipboard()
	}
}

func (a *app) readClipboard() {
	c := &a.clip
	if now, ok := a.pasteTarget(); !ok || now != *c.target {
		c.stopRead()
		return
	}
	if c.desktop == nil && !c.imageOnly {
		a.requestTerminalPaste()
		return
	}
	done := make(chan clipboardResult, 1)
	composing, only := c.target.focus == composer, c.imageOnly
	timeout := desktopTimeout
	if composing {
		timeout = 10 * time.Second
	}
	ctx, cancel := context.WithTimeout(a.ctx, timeout)
	c.read, c.cancel = done, cancel
	desktop, slot := c.desktop, c.readSlot
	var local []byte
	if only {
		local = a.localImage
	}
	kitty := a.p.graphics != nil && a.p.graphics.protocol == kittyProtocol
	a.wg.Go(func() {
		defer cancel()
		// A cancelled decoder may still be unwinding. Don't allocate
		// another full raster until it finishes.
		select {
		case slot <- struct{}{}:
			defer func() { <-slot }()
		case <-ctx.Done():
			done <- clipboardResult{err: ctx.Err()}
			return
		}
		if composing {
			if r := readPhoto(ctx, desktop, local, only, kitty); r.imagePaste {
				done <- r
				return
			}
		}
		text, err := desktop.Read(ctx, model.MaxTextBytes)
		done <- clipboardResult{text: text, err: err}
	})
}

func (a *app) requestTerminalPaste() {
	// OSC 52 has no request ID. Never reuse an outstanding query from a
	// different field, even when Ctrl+V is pressed again right away.
	if time.Since(a.clip.asked) < terminalTimeout {
		a.clip.stopRead()
		a.notify("Aún se espera la respuesta anterior. Prueba Ctrl+Mayús+V.")
		return
	}
	a.clip.asked = time.Now()
	a.clip.timeout = time.After(terminalTimeout)
	a.p.screen.GetClipboard()
}

func (c *clipboardState) stopRead() {
	if c.cancel != nil {
		c.cancel()
	}
	c.target, c.cancel, c.read, c.timeout = nil, nil, nil, nil
	c.imageOnly = false
}

func (a *app) clipboardReady(r clipboardResult) {
	c := &a.clip
	if c.target == nil {
		return
	}
	if r.imagePaste {
		target, local := *c.target, c.imageOnly && a.localImage != nil
		c.stopRead()
		if now, ok := a.pasteTarget(); ok && now == target && target.focus == composer {
			if a.attachPhoto(r) && local {
				a.localImage = nil
			}
		}
		return
	}
	if c.read != nil && errors.Is(r.err, clipboard.ErrUnavailable) {
		c.read = nil
		if now, ok := a.pasteTarget(); ok && now == *c.target {
			a.requestTerminalPaste()
			return
		}
	}
	target := *c.target
	c.stopRead()
	a.acceptPaste(target, r.text, r.err)
}

func (a *app) terminalPaste(ev *tcell.EventClipboard) {
	c := &a.clip
	if c.asked.IsZero() || ev.When().Before(c.asked) || time.Since(c.asked) >= terminalTimeout {
		return
	}
	c.asked = time.Time{}
	if c.timeout == nil || a.paste != nil {
		return
	}
	if len(ev.Data()) > model.MaxTextBytes {
		a.clipboardReady(clipboardResult{err: clipboard.ErrTooLarge})
	} else {
		a.clipboardReady(clipboardResult{text: string(ev.Data())})
	}
}
