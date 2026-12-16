package tui

import (
	"image"
	"strings"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type paste struct {
	strings.Builder
	target  pasteTarget
	discard bool
}

// While bracketed paste is active all key events are data, never actions.
// Buffer once, validate against the original destination and insert atomically.
func (a *app) event(ev tcell.Event) bool {
	switch ev := ev.(type) {
	case *tcell.EventResize:
		a.drag = textDrag{}
		if evWidth, evHeight := ev.Size(); evWidth < 32 || evHeight < 11 {
			a.cancelPaste()
		}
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
		a.drag = textDrag{}
		if a.blurred {
			a.cancelPaste()
			if a.maskOnBlur() {
				a.localImage = nil
			}
		}
		if !a.blurred && wasBlurred && a.maskOnBlur() {
			a.reveal()
		}
		if !a.blurred {
			a.history.detail.waitFocus = false
		}
	case *tcell.EventPaste:
		if ev.Start() {
			a.drag = textDrag{}
			a.clip.stopRead()
			target, ok := a.pasteTarget()
			a.paste = &paste{target: target, discard: !ok}
		} else if p := a.paste; p != nil {
			a.paste = nil
			if !p.discard && p.Len() != 0 {
				a.acceptPaste(p.target, p.String(), nil)
			}
		}
	case *tcell.EventClipboard:
		a.terminalPaste(ev)
	case *tcell.EventKey:
		if p := a.paste; p != nil {
			if !p.discard && p.Len() <= model.MaxTextBytes {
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
			if ev.Buttons() != tcell.ButtonNone {
				a.clip.stopRead()
			}
			a.mouse(ev)
		}
	case *tcell.EventError:
		return true
	}
	return false
}

func (a *app) cancelPaste() {
	a.cancelImageCopy()
	a.clip.stopRead()
	// Keep consuming bracketed data up to its end marker, even if the
	// original field disappeared. It must not turn into shortcuts.
	if a.paste != nil {
		a.paste = &paste{discard: true}
	}
}

func (a *app) key(ev *tcell.EventKey) bool {
	if a.drag.kind != noDrag || a.drag.clicks != 0 {
		a.drag = textDrag{}
	}
	k := clipboardKey(ev)
	if a.clip.target != nil {
		switch k {
		case tcell.KeyEnter, tcell.KeyCtrlV, tcell.KeyF5:
			// Don't send the previous draft while a read is outstanding.
			return false
		case tcell.KeyEsc:
			a.clip.stopRead()
			return false
		default:
			a.clip.stopRead()
		}
	}
	if a.blurred && k != tcell.KeyCtrlC {
		return false
	}
	switch k {
	case tcell.KeyCtrlC:
		if a.copySelectedImage() {
			return false
		}
		if a.chatActive() && a.interactive() && !a.layout.tooSmall && a.hasSelection() {
			a.copySelection()
			return false
		}
		// Ctrl+Insert, Cmd+C and Ctrl+Shift+C are copy-only shortcuts.
		return ev.Key() == tcell.KeyCtrlC && ev.Modifiers()&^tcell.ModCtrl == 0
	case tcell.KeyCtrlV, tcell.KeyF5:
		a.requestPaste(k == tcell.KeyF5)
		return false
	case tcell.KeyCtrlP:
		a.cancelImageCopy()
		a.clearSelection()
		a.localImage = nil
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
	if k == tcell.KeyEsc && a.clearSelection() {
		return false
	}
	switch k {
	case tcell.KeyCtrlK, tcell.KeyCtrlF, tcell.KeyCtrlG, tcell.KeyCtrlR, tcell.KeyTab, tcell.KeyBacktab:
		a.clearSelection()
	default:
		a.history.selection = textRange{}
	}
	switch k {
	case tcell.KeyCtrlA:
		if e := a.focusedEditor(); e != nil {
			e.selectRange(0, len(e.value))
		}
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
		a.reply(-1)
	case tcell.KeyCtrlD:
		if a.focus == composer && !a.opts.ReadOnly {
			a.removeLastPhoto()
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
			a.clearSelection()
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
			if !a.opts.ReadOnly {
				a.confirmReply()
			}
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
				d.verticalWith(step, lines, x, y, ev.Modifiers()&tcell.ModShift != 0)
			}
		}
	default:
		if k == tcell.KeyEnd && ev.Modifiers()&(tcell.ModCtrl|tcell.ModShift) == tcell.ModCtrl {
			a.clearSelection()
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
	before := e.value
	if !e.insert(text, limit) {
		if a.focus == composer {
			a.notify("El mensaje supera los 16 KiB. No se ha añadido el texto.")
		} else {
			a.notify("La búsqueda admite hasta 256 bytes.")
		}
		return
	}
	// Replacing a selection with identical text just moves the caret.
	// Keep any retry key for the unchanged message.
	if e.value != before {
		a.edited()
	}
}

func (a *app) editKey(ev *tcell.EventKey) {
	// insert resolves the editor and its byte limit itself.
	switch ev.Key() {
	case tcell.KeyRune:
		a.insert(string(ev.Rune()))
		return
	case tcell.KeyCtrlJ, tcell.KeyLF:
		if a.focus == composer {
			a.insert("\n")
		}
		return
	}
	e, _ := a.editor()
	if e == nil {
		return
	}
	before := e.value
	shift := ev.Modifiers()&tcell.ModShift != 0
	switch ev.Key() {
	case tcell.KeyBackspace, tcell.KeyBackspace2, tcell.KeyDelete, tcell.KeyCtrlW:
		switch {
		case e.selecting:
			e.erase(e.bounds())
		case ev.Key() == tcell.KeyDelete:
			e.erase(e.pos, e.after(e.pos))
		case e.pos == 0 && a.focus == composer && ev.Key() != tcell.KeyCtrlW:
			a.removeLastPhoto()
		case ev.Key() == tcell.KeyCtrlW:
			e.eraseWord()
		default:
			e.erase(e.before(e.pos), e.pos)
		}
	case tcell.KeyLeft, tcell.KeyRight:
		e.horizontal(ev.Key() == tcell.KeyRight, shift, ev.Modifiers()&tcell.ModCtrl != 0)
	case tcell.KeyHome:
		e.moveTo(0, shift)
	case tcell.KeyEnd, tcell.KeyCtrlE:
		e.moveTo(len(e.value), shift)
	case tcell.KeyCtrlU:
		*e = editor{}
		if a.focus == composer && a.draft().photos[0] != nil {
			a.draft().photos = draftPhotos{}
			a.edited()
		}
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
	if b == tcell.ButtonNone || b == tcell.Button1 && a.drag.kind != noDrag {
		a.continueDrag(x, y, b == tcell.ButtonNone)
		return
	}
	if b&tcell.Button1 != 0 {
		a.clearSelection()
		a.drag.press(image.Pt(x, y), ev.When())
	} else {
		a.drag = textDrag{}
	}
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
			a.clearSelection()
			a.focus = list
			a.move(-1)
		case b&tcell.WheelDown != 0:
			a.clearSelection()
			a.focus = list
			a.move(1)
		case b&tcell.Button1 != 0:
			if y == 2 {
				a.focus = findChat
				a.beginFieldDrag(x, y)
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
			if a.focus != findText {
				a.open()
			}
			a.beginFieldDrag(x, y)
		} else if y >= 2 && y < a.layout.bodyRows+2 {
			if cell, ok := a.historyCell(x, y); ok {
				a.drag.kind, a.drag.cell, a.drag.rev = dragHistory, cell, a.history.rev
				return
			}
			if !a.display.ShowMedia {
				return
			}
			for _, area := range a.history.shown {
				if image.Pt(x, y).In(area.Rectangle) {
					a.openZoom(area.id)
					return
				}
			}
		}
	}
}
