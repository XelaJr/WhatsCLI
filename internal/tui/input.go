package tui

import (
	"image"
	"strings"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type paste struct {
	strings.Builder
	focus   focus
	chatID  string
	discard bool
}

// While bracketed paste is active all key events are data, never actions.
// Buffer once, validate against the original destination and insert atomically.
func (a *app) event(ev tcell.Event) bool {
	switch ev := ev.(type) {
	case *tcell.EventResize:
		a.p.probed = false
		// tcell already invalidates text on resize. Sync also erases
		// Kitty's image IDs, so just replace their placements here.
		if g := a.p.graphics; g != nil {
			g.resized = true
			g.hasCell = false
		}
	case *tcell.EventFocus:
		wasBlurred := a.blurred
		a.blurred = !ev.Focused
		if a.blurred && a.paste != nil {
			a.paste.discard = true
		}
		if !a.blurred && wasBlurred && a.maskOnBlur() {
			a.reveal()
		}
		if !a.blurred {
			a.history.detail.waitFocus = false
		}
	case *tcell.EventPaste:
		if ev.Start() {
			a.paste = &paste{focus: a.focus, chatID: a.selected.ID, discard: !a.chatActive()}
		} else if p := a.paste; p != nil {
			a.paste = nil
			if !p.discard && a.chatActive() && a.interactive() && !a.layout.tooSmall && p.focus == a.focus && p.chatID == a.selected.ID {
				if p.Len() > model.MaxTextBytes {
					a.notify("El texto pegado supera los 16 KiB. No se ha añadido.")
					break
				}
				if a.focus == list {
					a.focus = findChat
				}
				a.insert(p.String())
			}
		}
	case *tcell.EventKey:
		if p := a.paste; p != nil {
			if p.Len() <= model.MaxTextBytes {
				switch ev.Key() {
				case tcell.KeyRune:
					p.WriteRune(ev.Rune())
				case tcell.KeyEnter:
					// ConPTY delivers LF as Ctrl+Enter and CR as Enter.
					// Keep them distinct until plain normalizes the entire paste.
					if ev.Modifiers()&tcell.ModCtrl != 0 {
						p.WriteByte('\n')
					} else {
						p.WriteByte('\r')
					}
				case tcell.KeyCtrlJ, tcell.KeyLF:
					p.WriteByte('\n')
				case tcell.KeyTab:
					p.WriteByte(' ')
				}
			}
			return false
		}
		return a.key(ev)
	case *tcell.EventMouse:
		if a.paste == nil {
			a.mouse(ev)
		}
	case *tcell.EventError:
		return true
	}
	return false
}

func (a *app) key(ev *tcell.EventKey) bool {
	k := ev.Key()
	if a.blurred && k != tcell.KeyCtrlC {
		return false
	}
	switch k {
	case tcell.KeyCtrlC:
		return true
	case tcell.KeyCtrlP:
		a.hidden = !a.hidden
		if !a.hidden {
			a.reveal()
		}
		return false
	case tcell.KeyCtrlL:
		a.sync, a.want = true, all
		a.markFailed = ""
		a.history.retryPreviews()
		a.recovery.recent = nil
		return false
	}
	if a.hidden || a.revalidating {
		return false
	}
	if !a.interactive() {
		return k == tcell.KeyEsc || (k == tcell.KeyEnter && a.opts.LoginOnly && a.status.Online)
	}
	if k == tcell.KeyF2 || k == tcell.KeyF3 {
		a.toggleDisplay(k)
		return false
	}
	if k == tcell.KeyF1 || (a.focus == list && k == tcell.KeyRune && ev.Rune() == '?') {
		a.help, a.helpTop = !a.help, 0
		a.reveal()
		return false
	}
	if a.help {
		switch k {
		case tcell.KeyEsc, tcell.KeyEnter:
			a.help = false
			a.reveal()
		case tcell.KeyUp:
			a.helpTop--
		case tcell.KeyDown:
			a.helpTop++
		case tcell.KeyPgUp:
			a.helpTop -= max(1, a.p.height-5)
		case tcell.KeyPgDn:
			a.helpTop += max(1, a.p.height-5)
		}
		return false
	}
	if a.history.zoom != "" {
		if k == tcell.KeyRune && (ev.Rune() == '1' || ev.Rune() == '+' || ev.Rune() == '=') &&
			a.virtualPixels() && !a.history.detail.windowFailed {
			a.history.detail.actual = true
			a.history.detail.windowRequested = true
			return false
		}
		if k == tcell.KeyRune && (ev.Rune() == 'v' || ev.Rune() == 'V') && a.openPhoto != nil {
			a.history.detail.windowRequested = true
			a.history.detail.windowFailed = false
			return false
		}
		a.history.imageKey(ev)
		return false
	}
	if a.layout.tooSmall {
		return false
	}
	switch k {
	case tcell.KeyF4:
		if a.display.ShowMedia && a.layout.mainWidth > 0 {
			a.enlarge()
		}
	case tcell.KeyCtrlK:
		if a.focus == findText || a.focus == selectReply {
			a.newest()
		}
		a.focus = findChat
	case tcell.KeyCtrlF:
		if a.selected.ID != "" {
			a.focus = findText
		}
	case tcell.KeyCtrlG:
		a.switchGroup()
	case tcell.KeyCtrlR:
		if !a.opts.ReadOnly {
			a.reply(-1)
		}
	case tcell.KeyCtrlY:
		if a.focus == composer && !a.opts.ReadOnly {
			a.draft().recover()
		}
	case tcell.KeyEsc:
		a.escape()
	case tcell.KeyTab, tcell.KeyBacktab:
		if a.focus == composer || a.focus == selectReply || a.focus == findText {
			a.newest()
			a.focus = list
		} else {
			a.open()
		}
	case tcell.KeyPgUp, tcell.KeyPgDn:
		step := max(1, a.layout.bodyRows-2)
		if a.focus == selectReply {
			a.focus = composer
		}
		if k == tcell.KeyPgUp {
			a.scroll(step)
		} else {
			a.scroll(-step)
		}
	case tcell.KeyEnter:
		switch a.focus {
		case list, findChat:
			a.open()
		case composer:
			if ev.Modifiers()&(tcell.ModShift|tcell.ModAlt) != 0 {
				a.insert("\n")
			} else {
				a.send()
			}
		case findText:
			a.searchAt = nil
			a.want |= messages
		case selectReply:
			a.confirmReply()
		}
	case tcell.KeyUp, tcell.KeyDown:
		step := 1
		if k == tcell.KeyUp {
			step = -1
		}
		switch a.focus {
		case list, findChat:
			a.move(step)
		case findText:
			a.scroll(-step)
		case selectReply:
			a.reply(step)
		case composer:
			d := a.draft()
			if d.value == "" {
				a.scroll(-step)
			} else {
				lines, x, y := a.cachedComposerLayout(d, a.layout.inputWidth)
				d.verticalWith(step, lines, x, y)
			}
		}
	default:
		if k == tcell.KeyEnd && ev.Modifiers()&tcell.ModCtrl != 0 {
			a.newest()
			if a.focus == findText || a.focus == selectReply {
				a.focus = composer
			}
		} else if a.focus == list {
			a.listKey(ev)
		} else {
			a.editKey(ev)
		}
	}
	return false
}

func (h *timeline) imageKey(ev *tcell.EventKey) {
	d := &h.detail
	switch ev.Key() {
	case tcell.KeyF4, tcell.KeyEsc, tcell.KeyEnter:
		h.zoomTo("")
	case tcell.KeyRune:
		switch ev.Rune() {
		case '1', '+', '=':
			d.setActual(true)
		case '0', '-':
			d.setActual(false)
		}
	case tcell.KeyPgUp:
		h.stepImage(-1)
	case tcell.KeyPgDn:
		h.stepImage(1)
	case tcell.KeyLeft, tcell.KeyRight, tcell.KeyUp, tcell.KeyDown:
		step := 1
		if ev.Key() == tcell.KeyLeft || ev.Key() == tcell.KeyUp {
			step = -1
		}
		if !d.actual {
			h.stepImage(step)
		} else if ev.Key() == tcell.KeyLeft || ev.Key() == tcell.KeyRight {
			d.pan(step, 0)
		} else {
			d.pan(0, step)
		}
	}
}

func (a *app) escape() {
	switch a.focus {
	case findChat:
		a.clearSearch()
	case list:
		if a.search.value != "" {
			a.clearSearch()
		}
	case findText, selectReply:
		a.focus, a.history.reply = composer, ""
		a.newest()
	case composer:
		d := a.draft()
		switch {
		case d.replyTo != "":
			d.replyTo, d.key, d.issue = "", "", ""
		case a.history.scroll > 0 || a.history.current() != "":
			a.newest()
		default:
			a.focus = list
		}
	}
}

func (a *app) listKey(ev *tcell.EventKey) {
	switch ev.Key() {
	case tcell.KeyHome:
		a.choose(a.group, 0)
	case tcell.KeyEnd:
		a.choose(a.group, len(a.chats[a.group].items)-1)
	case tcell.KeyRight:
		a.open()
	case tcell.KeyRune:
		switch ev.Rune() {
		case '/':
			a.focus = findChat
		case 'j':
			a.move(1)
		case 'k':
			a.move(-1)
		default:
			a.focus = findChat
			a.insert(string(ev.Rune()))
		}
	}
}

func (a *app) editor() (*editor, int) {
	switch a.focus {
	case composer:
		if a.opts.ReadOnly {
			return nil, 0
		}
		return &a.draft().editor, model.MaxTextBytes
	case findChat:
		return &a.search, 256
	case findText:
		return &a.history.search, 256
	default:
		return nil, 0
	}
}

func (a *app) edited() {
	if a.focus == composer {
		d := a.draft()
		d.issue, d.key = "", ""
	} else {
		a.searchChanged()
	}
}

func (a *app) insert(text string) {
	e, limit := a.editor()
	if e == nil || text == "" {
		return
	}
	text = plain(text, a.focus == composer)
	if text == "" {
		return
	}
	if !e.insert(text, limit) {
		if a.focus == composer {
			a.notify("El mensaje supera los 16 KiB. No se ha añadido el texto.")
		} else {
			a.notify("La búsqueda admite hasta 256 bytes.")
		}
		return
	}
	a.edited()
}

func (a *app) editKey(ev *tcell.EventKey) {
	e, _ := a.editor()
	if e == nil {
		return
	}
	before := e.value
	switch ev.Key() {
	case tcell.KeyRune:
		a.insert(string(ev.Rune()))
		return
	case tcell.KeyCtrlJ, tcell.KeyLF:
		if a.focus == composer {
			a.insert("\n")
		}
		return
	case tcell.KeyBackspace, tcell.KeyBackspace2:
		e.erase(e.before(e.pos), e.pos)
	case tcell.KeyDelete:
		e.erase(e.pos, e.after(e.pos))
	case tcell.KeyLeft:
		e.pos = e.before(e.pos)
	case tcell.KeyRight:
		e.pos = e.after(e.pos)
	case tcell.KeyHome, tcell.KeyCtrlA:
		e.pos = 0
	case tcell.KeyEnd, tcell.KeyCtrlE:
		e.pos = len(e.value)
	case tcell.KeyCtrlU:
		*e = editor{}
	case tcell.KeyCtrlW:
		e.eraseWord()
	}
	if before != e.value {
		a.edited()
	}
}

func (a *app) mouse(ev *tcell.EventMouse) {
	if !a.active() || !a.interactive() || a.layout.tooSmall {
		return
	}
	x, y := ev.Position()
	b := ev.Buttons()
	if a.history.zoom != "" {
		d := &a.history.detail
		switch {
		case b&(tcell.WheelUp|tcell.WheelDown|tcell.WheelLeft|tcell.WheelRight) != 0:
			step := 1
			if b&(tcell.WheelUp|tcell.WheelLeft) != 0 {
				step = -1
			}
			if !d.actual {
				a.history.stepImage(step)
			} else if ev.Modifiers()&tcell.ModShift != 0 || b&(tcell.WheelLeft|tcell.WheelRight) != 0 {
				d.pan(step, 0)
			} else {
				d.pan(0, step)
			}
		case b&tcell.Button1 != 0:
			a.history.zoomTo("")
		}
		return
	}
	if x < a.layout.sidebar {
		switch {
		case b&tcell.WheelUp != 0:
			a.focus = list
			a.move(-1)
		case b&tcell.WheelDown != 0:
			a.focus = list
			a.move(1)
		case b&tcell.Button1 != 0:
			if y == 2 {
				a.focus = findChat
				return
			}
			for i, section := range a.layout.sections {
				if y >= section.start && y < section.start+section.count {
					a.choose(i, a.chats[i].top+y-section.start)
					a.open()
					return
				}
			}
		}
		return
	}
	switch {
	case b&tcell.WheelUp != 0:
		a.scroll(3)
	case b&tcell.WheelDown != 0:
		a.scroll(-3)
	case b&tcell.Button1 != 0:
		if y == 0 && a.layout.sidebar == 0 {
			a.focus = list
		} else if y >= a.layout.inputY && y < a.p.height-2 {
			a.open()
		} else if a.display.ShowMedia {
			for _, area := range a.history.shown {
				if image.Pt(x, y).In(area.Rectangle) {
					a.history.zoomTo(area.id)
					return
				}
			}
		}
	}
}
