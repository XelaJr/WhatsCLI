package tui

import (
	"fmt"
	"strconv"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type section struct {
	start, count int
}

type layout struct {
	tooSmall                     bool
	sidebar, mainX, mainWidth    int
	bodyRows, inputY, inputWidth int
	sections                     [2]section
}

func (a *app) draw() {
	p := a.p
	p.begin()
	w, h := p.width, p.height
	a.layout = layout{tooSmall: w < 32 || h < 11}
	switch {
	case a.hidden:
		p.center(h/2, "Ctrl+P para volver", p.muted)
	case a.blurred:
		// On focus-aware terminals, leave the inactive pane empty.
	case a.revalidating:
		if a.notice != "" {
			p.center(h/2, a.notice, p.warning)
		} else {
			p.center(h/2, "Actualizando…", p.muted)
		}
	case !a.interactive():
		a.drawLogin()
	case a.help:
		a.drawHelp()
	case a.layout.tooSmall:
		p.center(h/2, "Amplía a 32 × 11", p.muted)
	default:
		a.drawClient(time.Now())
	}
	p.show(a.sync)
	a.sync = false
}

func (a *app) drawClient(now time.Time) {
	p, l := a.p, &a.layout
	w, h := p.width, p.height
	switch {
	case w >= 74:
		l.sidebar = max(24, min(38, w*3/10))
		l.mainX = l.sidebar + 1
	case a.focus == list || a.focus == findChat:
		l.sidebar, l.mainX = w, w
	}
	l.mainWidth = w - l.mainX
	p.rule(0, 1, w)
	p.rule(0, h-2, w)
	if l.sidebar > 0 && l.mainWidth > 0 {
		for y := 0; y < h-2; y++ {
			p.put(l.sidebar, y, 1, "│", p.line)
		}
		p.put(l.sidebar, 1, 1, "┼", p.line)
		p.put(l.sidebar, h-2, 1, "┴", p.line)
	}
	if l.sidebar > 0 {
		a.drawSidebar(now)
	}
	if l.mainWidth > 0 {
		a.drawHeader()
		a.drawComposer(now)
		a.drawHistory(now)
	}
	a.drawFooter()
}

func (a *app) connectionLabel() (string, tcell.Style) {
	p := a.p
	switch {
	case a.opts.ReadOnly:
		return "Solo lectura", p.muted
	case a.status.Demo:
		return "● Demo", p.accent
	case a.status.Online:
		return "● En línea", p.accent
	case a.status.State == "connecting":
		return "◌ Conectando", p.muted
	default:
		return "○ Sin red", p.warning
	}
}

func (a *app) drawSidebar(now time.Time) {
	p, l := a.p, &a.layout
	width := l.sidebar
	state, style := a.connectionLabel()
	p.put(1, 0, 8, "WhatsCLI", p.bold)
	p.put(width-cells(state)-1, 0, cells(state), state, style)
	if a.focus == findChat {
		p.put(1, 2, 1, "/", p.accent)
		p.input(3, 2, width-4, a.search)
	} else if a.search.value != "" {
		p.put(1, 2, width-2, elide("/ "+a.search.value, width-2), p.name)
	} else {
		p.put(1, 2, width-2, "/ Buscar chats", p.muted)
	}
	top := 3
	if p.height >= 15 {
		top++
	}
	n := p.height - 2 - top - 2
	direct, groups := len(a.chats[0].items), len(a.chats[1].items)
	if direct+groups == 0 {
		label := "Sin conversaciones"
		switch {
		case a.searchAt != nil || a.reading:
			label = "Buscando…"
		case a.search.value != "":
			label = "Sin coincidencias"
		case !a.status.Synced && !a.status.Demo:
			label = "Sincronizando…"
		}
		p.put(1, top+1, width-2, label, p.muted)
		return
	}
	// Allocate spare rows to the busy section. Both headings and at least
	// one entry in each nonempty list remain reachable in small windows.
	aRows := min(max(1, direct), max(n/2, n-max(1, groups)))
	bRows := min(max(1, groups), n-aRows)
	for i, rows := range []int{aRows, bRows} {
		c := &a.chats[i]
		nItems := len(c.items)
		if a.group == i {
			if at := a.index(); at >= 0 {
				c.top = min(at, max(c.top, at-rows+1))
			}
		}
		c.top = max(0, min(c.top, nItems-rows))
		title := []string{"Chats", "Grupos"}[i]
		count := strconv.Itoa(nItems)
		if c.current() != "" || c.next != "" {
			count = "p. " + strconv.Itoa(len(c.trail)+1)
		}
		if c.top > 0 || c.current() != "" {
			count = "↑ " + count
		}
		if c.top+rows < nItems || c.next != "" {
			count += " ↓"
		}
		titleStyle := p.bold
		if i == a.group && (a.focus == list || a.focus == findChat) {
			titleStyle = p.accent
		}
		end := p.put(1, top, width-2, title, titleStyle)
		p.rule(end+1, top, width-cells(count)-end-3)
		p.put(width-cells(count)-1, top, cells(count), count, p.muted)
		top++
		l.sections[i] = section{top, min(nItems, rows)}
		if nItems == 0 {
			p.put(2, top, width-2, "—", p.muted)
		}
		for j := range l.sections[i].count {
			a.drawChat(c.items[c.top+j], top+j, now)
		}
		top += rows
		// Separate short sections without wasting space on long lists.
		if i == 0 && top+1+bRows < p.height-2 {
			top++
		}
	}
}

func (a *app) drawChat(chat model.Chat, y int, now time.Time) {
	p, w := a.p, a.layout.sidebar
	nameStyle, rightStyle := p.text, p.muted
	prefix := ""
	if chat.Unread > 0 {
		nameStyle = p.bold
		prefix = strconv.Itoa(min(chat.Unread, 99))
		if chat.Unread > 99 {
			prefix += "+"
		}
	}
	if d := a.drafts[chat.ID]; d != nil {
		switch {
		case d.issue != "" || len(d.unsent) > 0:
			prefix = "!"
		case d.value != "":
			prefix = "✎"
		}
	}
	selected := chat.ID == a.selected.ID
	if selected {
		nameStyle = p.selected
		if a.focus == list || a.focus == findChat {
			nameStyle = p.active
		}
		p.fill(0, y, w, " ", nameStyle)
		p.put(0, y, 1, "▌", nameStyle)
		rightStyle = nameStyle
	}
	clock := ""
	if chat.Timestamp > 0 {
		t := time.Unix(chat.Timestamp, 0)
		switch {
		case sameDay(t, now):
			clock = t.Format("15:04")
		case sameDay(t, now.AddDate(0, 0, -1)):
			clock = "Ayer"
		default:
			clock = t.Format("02/01")
		}
	}
	x := w - 1 - cells(clock)
	p.put(x, y, 5, clock, rightStyle)
	if prefix != "" {
		s := p.accent
		if selected {
			s = nameStyle
		} else if prefix == "!" || prefix == "✎" {
			s = p.warning
		}
		x -= cells(prefix) + 1
		p.put(x, y, cells(prefix), prefix, s)
	}
	p.put(2, y, x-3, elide(chatName(chat), x-3), nameStyle)
}

func (a *app) drawHeader() {
	p, l, chat := a.p, a.layout, a.selected
	x, end := l.mainX+1, p.width-1
	if l.sidebar == 0 {
		x = p.put(x, 0, 2, "‹ ", p.accent)
	}
	if chat.ID == "" {
		p.put(x, 0, end-x, "Conversación", p.muted)
		return
	}
	if l.sidebar == 0 && l.mainWidth >= 54 {
		status, style := a.connectionLabel()
		end -= cells(status)
		p.put(end, 0, cells(status), status, style)
		end -= 2
	}
	name, id := chatName(chat), identifier(chat)
	if id == name {
		p.put(x, 0, end-x, elide(name, end-x), p.bold)
		return
	}
	id = elide(id, max(10, end-x-9))
	name = elide(name, end-x-cells(id)-3)
	x = p.put(x, 0, end-x, name, p.bold)
	p.put(x+2, 0, end-x-2, id, p.muted)
}

func (a *app) drawComposer(now time.Time) {
	p, l := a.p, &a.layout
	x, width := l.mainX+1, l.mainWidth-2
	l.inputWidth = width - 3
	d := a.drafts[a.selected.ID]
	if d == nil {
		d = &draft{}
	}
	lines, col, row := d.layout(l.inputWidth)
	count := min(len(lines), 4, max(1, p.height-9))
	start := max(0, row-count+1)
	info := ""
	infoStyle := p.warning
	switch {
	case a.focus == selectReply:
		info, infoStyle = "Elige un mensaje con ↑↓ y confirma con Intro", p.accent
	case a.focus == findText:
		info, infoStyle = "Buscar en esta conversación", p.accent
		count = 1
	case d.issue != "":
		info = d.issue
	case len(d.unsent) > 0:
		info = "Ctrl+Y recupera el mensaje sin confirmar"
	case d.pending:
		info, infoStyle = "Enviando…", p.muted
	case d.replyTo != "":
		info, infoStyle = "↳ "+d.preview, p.name
		if d.replyExpiry > 0 && d.replyExpiry <= now.Unix() {
			info, infoStyle = "Mensaje caducado. Esc cancela la respuesta.", p.warning
		}
	}
	l.inputY = p.height - 2 - count
	rule := l.inputY - 1
	if info != "" {
		p.put(x, rule, width, elide(info, width), infoStyle)
		rule--
	}
	l.bodyRows = rule - 2
	p.rule(l.mainX, rule, l.mainWidth)
	if l.sidebar > 0 {
		p.put(l.sidebar, rule, 1, "├", p.line)
	}
	a.scrollHint(l.mainX, rule, l.mainWidth, p.accent)
	y := l.inputY
	if a.focus == findText {
		p.put(x, y, 2, "/ ", p.accent)
		p.input(x+2, y, l.inputWidth, a.history.search)
		return
	}
	if a.opts.ReadOnly {
		p.put(x, y, width, elide("Solo lectura · Ctrl+F busca mensajes", width), p.muted)
		return
	}
	promptStyle := p.muted
	if a.focus == composer {
		promptStyle = p.accent
		p.cursorX, p.cursorY = x+2+col, y+row-start
	}
	p.put(x, y, 1, "›", promptStyle)
	if d.value == "" {
		hint := "Intro para escribir"
		if a.focus == composer {
			hint = "Escribe un mensaje…"
		} else if a.selected.ID == "" {
			hint = "Selecciona un chat"
		}
		p.put(x+2, y, l.inputWidth, hint, p.muted)
		return
	}
	for i, l := range lines[start : start+count] {
		p.put(x+2, y+i, width-2, l.text, p.text)
	}
}

func (a *app) drawFooter() {
	p := a.p
	y := p.height - 1
	if a.notice != "" {
		p.put(1, y, p.width-2, elide(a.notice, p.width-2), p.warning)
		return
	}
	if a.status.State == "error" && a.status.Detail != "" {
		p.put(1, y, p.width-2, elide(plain(a.status.Detail, false), p.width-2), p.warning)
		return
	}
	var actions []string
	switch a.focus {
	case list:
		actions = []string{"↑↓ Elegir", "Intro Abrir", "/ Buscar"}
	case composer:
		if a.opts.ReadOnly {
			actions = []string{"↑↓ Desplazar", "Esc Volver"}
		} else {
			actions = []string{"Intro Enviar", "Esc Volver", "^R Responder"}
		}
	case findChat:
		actions = []string{"↑↓ Elegir", "Intro Abrir", "Esc Limpiar"}
	case findText:
		actions = []string{"↑↓ Desplazar", "Esc Volver"}
	case selectReply:
		actions = []string{"↑↓ Elegir", "Intro Responder", "Esc Cancelar"}
	}
	actions = append(actions, "F1 Ayuda", "^P Ocultar", "^C Salir", "^F Mensajes", "^G Chats/grupos")
	p.hints(y, actions...)
}

func (a *app) drawHelp() {
	p := a.p
	lines := []string{
		"↑ ↓ o j k     Elegir conversación",
		"Ctrl+G        Alternar chats y grupos",
		"Intro o Tab   Abrir el chat o volver a la lista con Tab",
		"/ o Ctrl+K    Buscar un chat por nombre o identificador",
		"Ctrl+F        Buscar palabras en la conversación",
		"RePág AvPág   Desplazar el historial y cambiar de página",
		"Ctrl+Fin      Volver al mensaje más reciente",
		"Ctrl+R        Elegir un mensaje con ↑↓ para responder",
		"Intro         Enviar el texto al destinatario visible",
		"Ctrl+J        Insertar un salto de línea",
		"Ctrl+W / U    Borrar una palabra o vaciar el campo",
		"Ctrl+Y        Recuperar un borrador de un envío fallido",
		"Esc           Cancelar la acción o volver a la lista",
		"Ctrl+P        Ocultar o mostrar la pantalla",
		"Ctrl+L        Actualizar los datos y redibujar",
		"Ctrl+C        Salir y descartar los borradores locales",
		"",
		"✓ Enviado   ✓✓ Entregado   ✓✓ en verde leído   ? Sin confirmar",
		"Al abrir un chat solo se actualiza el contador local.",
		"Comprueba el identificador de destino antes del envío.",
	}
	if a.selected.ID != "" {
		lines = append(lines, "Destino actual  "+plain(a.selected.ID, false))
	}
	n := max(1, p.height-5)
	a.helpTop = max(0, min(a.helpTop, len(lines)-n))
	x := max(1, (p.width-66)/2)
	y := max(1, (p.height-min(n, len(lines))-3)/2)
	status := fmt.Sprintf("WhatsCLI %s   ·   Teclado", plain(a.opts.Version, false))
	p.put(x, y-1, p.width-x-1, status, p.accent)
	for i, s := range lines[a.helpTop:min(len(lines), a.helpTop+n)] {
		p.put(x, y+1+i, p.width-x-1, elide(s, p.width-x-1), p.text)
	}
	p.hints(p.height-1, "Esc Volver", "↑↓ Desplazar", "^P Ocultar", "^C Salir")
}
