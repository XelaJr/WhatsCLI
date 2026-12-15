package tui

import (
	"fmt"
	"strconv"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type section struct {
	start, count int
}

type layout struct {
	tooSmall, media              bool
	sidebar, mainX, mainWidth    int
	bodyRows, inputY, inputWidth int
	sections                     [2]section
}

var sectionTitles = [2]string{"Chats", "Grupos"}

func (a *app) draw() {
	p := a.p
	p.begin()
	if p.reports != nil && !p.probed && a.display.ShowMedia && a.interactive() && a.active() {
		p.probed = true
		p.tty.probe(p.protocol)
	}
	w, h := p.width, p.height
	a.layout = layout{tooSmall: w < 32 || h < 11}
	a.syncWindow()
	switch {
	case a.hidden:
		p.center(h/2, "Ctrl+P para volver", p.muted)
	case a.window != nil:
		p.center(h/2, "Imagen abierta en WhatsCLI", p.muted)
	case a.blurred && a.maskOnBlur():
		// On focus-aware terminals, leave the inactive pane empty.
	case a.revalidating:
		if a.notice != "" && a.noticeStyle == p.warning {
			p.center(h/2, a.notice, p.warning)
		} else {
			p.center(h/2, "Actualizando…", p.muted)
		}
	case a.status.State == "loading":
		// The first snapshot may be a demo or an already linked session.
		p.center(h/2, "Cargando…", p.muted)
	case !a.interactive():
		a.drawLogin()
	case a.help:
		a.drawHelp()
	case a.layout.tooSmall:
		p.center(h/2, "Amplía a 32 × 11", p.muted)
	default:
		now := time.Now()
		if !a.drawZoom(now) {
			a.drawClient(now)
		}
	}
	if a.blurred {
		p.cursorX, p.cursorY = -1, -1
	}
	p.show(a.sync)
	a.sync = false
	a.loadVisiblePreview()
	a.scheduleRecovery()
}

func (a *app) drawClient(now time.Time) {
	p, l := a.p, &a.layout
	w, h := p.width, p.height
	todayStart, todayEnd := dayBounds(now)
	yestStart := time.Unix(todayStart, 0).AddDate(0, 0, -1).Unix()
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
			p.putRune(l.sidebar, y, '│', p.line)
		}
		p.putRune(l.sidebar, 1, '┼', p.line)
		p.putRune(l.sidebar, h-2, '┴', p.line)
	}
	if l.sidebar > 0 {
		a.drawSidebar(todayStart, todayEnd, yestStart)
		if l.mainWidth == 0 && a.display.KeepVisible {
			p.put(2, 1, 18, " Visible sin foco ", p.warning)
		}
	}
	if l.mainWidth > 0 {
		a.drawHeader()
		a.drawComposer(now)
		a.drawHistory(now, todayStart, todayEnd, yestStart)
		a.scrollHint(l.mainX, 2+l.bodyRows, l.mainWidth, p.accent)
	}
	a.drawFooter()
}

func (a *app) connectionLabel() (string, int, styleID) {
	p := a.p
	switch {
	case a.opts.ReadOnly:
		return "Solo lectura", 12, p.muted
	case a.status.Online && !a.status.Synced:
		return "Sincronizando", 13, p.warning
	case a.status.Demo:
		return "● Demo", 6, p.accent
	case a.status.Online:
		return "● En línea", 10, p.accent
	case a.status.State == "connecting":
		return "◌ Conectando", 12, p.muted
	default:
		return "○ Sin red", 9, p.warning
	}
}

func (a *app) drawSidebar(todayStart, todayEnd, yestStart int64) {
	p, l := a.p, &a.layout
	width := l.sidebar
	state, stateW, style := a.connectionLabel()
	p.put(1, 0, 8, "WhatsCLI", p.bold)
	p.put(width-stateW-1, 0, stateW, state, style)
	if a.focus == findChat {
		p.putRune(1, 2, '/', p.accent)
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
	sectionRows := [2]int{aRows, bRows}
	var numBuf [16]byte
	for i, rows := range sectionRows {
		c := &a.chats[i]
		nItems := len(c.items)
		if a.group == i {
			if at := a.index(); at >= 0 {
				c.top = min(at, max(c.top, at-rows+1))
			}
		}
		c.top = max(0, min(c.top, nItems-rows))
		hasUp := c.top > 0 || c.current() != ""
		hasDown := c.top+rows < nItems || c.next != ""
		isPaged := c.current() != "" || c.next != ""
		num := numBuf[:0]
		if isPaged {
			num = append(num, 'p', '.', ' ')
			num = strconv.AppendInt(num, int64(len(c.trail)+1), 10)
		} else {
			num = strconv.AppendInt(num, int64(nItems), 10)
		}
		countW := len(num)
		if hasUp {
			countW += 2
		}
		if hasDown {
			countW += 2
		}
		titleStyle := p.bold
		if i == a.group && (a.focus == list || a.focus == findChat) {
			titleStyle = p.accent
		}
		end := p.put(1, top, width-2, sectionTitles[i], titleStyle)
		p.rule(end+1, top, width-countW-end-3)
		cx := width - countW - 1
		if hasUp {
			p.putRune(cx, top, '↑', p.muted)
			cx += 2
		}
		cx = p.putASCII(cx, top, len(num), num, p.muted)
		if hasDown {
			p.putRune(cx+1, top, '↓', p.muted)
		}
		top++
		l.sections[i] = section{top, min(nItems, rows)}
		if nItems == 0 {
			p.putRune(2, top, '—', p.muted)
		}
		for j := range l.sections[i].count {
			a.drawChat(c.items[c.top+j], top+j, todayStart, todayEnd, yestStart)
		}
		top += rows
		// Separate short sections without wasting space on long lists.
		if i == 0 && top+1+bRows < p.height-2 {
			top++
		}
	}
}

func (a *app) drawChat(chat model.Chat, y int, todayStart, todayEnd, yestStart int64) {
	p, w := a.p, a.layout.sidebar
	nameStyle, rightStyle := p.text, p.muted
	var badgeBuf [3]byte
	badge := badgeBuf[:0]
	var badgeRune rune
	if chat.Unread > 0 {
		nameStyle = p.bold
		u := min(chat.Unread, 99)
		badge = strconv.AppendInt(badge, int64(u), 10)
		if chat.Unread > 99 {
			badge = append(badge, '+')
		}
	}
	if d := a.drafts[chat.ID]; d != nil {
		switch {
		case d.issue != "" || len(d.unsent) > 0:
			badge, badgeRune = badge[:0], '!'
		case d.value != "":
			badge, badgeRune = badge[:0], '✎'
		}
	}
	selected := chat.ID == a.selected.ID
	if selected {
		nameStyle = p.selected
		if a.focus == list || a.focus == findChat {
			nameStyle = p.active
		}
		p.fill(0, y, w, ' ', nameStyle)
		p.putRune(0, y, '▌', nameStyle)
		rightStyle = nameStyle
	}
	x := w - 1
	if chat.Timestamp > 0 {
		switch {
		case chat.Timestamp >= todayStart && chat.Timestamp < todayEnd:
			clk := formatHHMM(chat.Timestamp)
			x -= 5
			p.putASCII(x, y, 5, clk[:], rightStyle)
		case chat.Timestamp >= yestStart && chat.Timestamp < todayStart:
			x -= 4
			p.put(x, y, 4, "Ayer", rightStyle)
		default:
			clk := formatDDMM(time.Unix(chat.Timestamp, 0))
			x -= 5
			p.putASCII(x, y, 5, clk[:], rightStyle)
		}
	}
	if badgeRune != 0 {
		s := p.warning
		if selected {
			s = nameStyle
		}
		x -= 2
		p.putRune(x, y, badgeRune, s)
	} else if len(badge) > 0 {
		s := p.accent
		if selected {
			s = nameStyle
		}
		x -= len(badge) + 1
		p.putASCII(x, y, len(badge), badge, s)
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
		status, statusW, style := a.connectionLabel()
		end -= statusW
		p.put(end, 0, statusW, status, style)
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
	var empty draft
	if d == nil {
		d = &empty
	}
	lines, col, row := d.layoutInto(a.composerLines, l.inputWidth)
	a.composerLines = lines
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
	case a.status.Online && !a.status.Synced && l.sidebar == 0 && l.mainWidth < 54:
		info = "Sincronizando…"
	case d.replyTo != "":
		// Derive the preview from the live index. Storing a copy in the
		// draft could resurrect a message after deletion or expiration.
		info, infoStyle = "↳ "+time.Unix(d.replyAt, 0).Format("02/01/2006 15:04"), p.name
		for _, m := range a.history.items {
			if m.ID == d.replyTo {
				if m.Kind == "deleted" {
					info, infoStyle = "Mensaje eliminado. Esc cancela la respuesta.", p.warning
				} else {
					info = "↳ " + sender(m, a.selected) + "  " + plain(m.Text, false)
				}
				break
			}
		}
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
		p.putRune(l.sidebar, rule, '├', p.line)
	}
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
	p.putRune(x, y, '›', promptStyle)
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
		p.put(1, y, p.width-2, elide(a.notice, p.width-2), a.noticeStyle)
		return
	}
	if a.status.State == "error" && a.status.Detail != "" {
		p.put(1, y, p.width-2, elide(plain(a.status.Detail, false), p.width-2), p.warning)
		return
	}
	// Leave room for privacy and help even when the contextual shortcuts
	// change. Compose the rest in place, without allocating per frame.
	var actions []string
	switch {
	case a.focus == list:
		actions = []string{"↑↓ Elegir", "Intro Abrir", "/ Buscar"}
	case a.focus == findChat:
		actions = []string{"↑↓ Elegir", "Intro Abrir", "Esc Limpiar"}
	case a.focus == selectReply:
		actions = []string{"↑↓ Elegir", "Intro Responder", "Esc Cancelar"}
	case a.focus == findText || a.opts.ReadOnly:
		actions = []string{"↑↓ Desplazar", "Esc Volver"}
	default:
		actions = []string{"Intro Enviar", "Esc Volver", "^R Responder"}
	}
	if p.width < 80 {
		// Two-column gaps on compact screens. Keep the three common
		// shortcuts reachable even in the narrowest conversation.
		room := p.width - 1 - len("^P Ocultar  F1 Ayuda  ^C Salir")
		for i, action := range actions {
			room -= cells(action) + 2
			if room < 0 {
				actions = actions[:i]
				break
			}
		}
	}
	x := p.hintsFrom(1, y, actions...)
	x = p.hintsFrom(x, y, "^P Ocultar", "F1 Ayuda", "^C Salir")
	if a.previews.source != nil && !a.layout.media {
		x = p.hintsFrom(x, y, "F2 Fotos")
	}
	privacy := "F3 Privacidad"
	if x+13 > p.width {
		privacy = "F3 Foco"
	}
	p.hintsFrom(x, y, privacy, "^F Mensajes", "^G Chats/grupos")
}

func (a *app) drawHelp() {
	p := a.p
	type hint struct {
		key, action string
		indent      int
	}
	var lines []hint
	width := min(66, p.width-2)
	keyWidth := 14
	privacy := "Ocultar al perder el foco"
	enlarge := "Ampliar la última imagen visible · ← → para cambiar"
	if width < 44 {
		keyWidth = 3
		privacy = "Ocultar sin foco"
		enlarge = "Ampliar la última imagen"
	}
	add := func(key, action string) {
		indent := 0
		if key != "" {
			indent = keyWidth
		}
		for _, part := range wrap(action, width-indent) {
			lines = append(lines, hint{key, part.text, indent})
			if key != "" {
				key = " "
			}
		}
	}
	if a.previews.source == nil {
		add("F2", "Fotos y stickers en la ventana principal")
	} else if a.display.ShowMedia {
		add("F2", "Fotos y stickers · Visibles")
	} else {
		add("F2", "Fotos y stickers · Ocultos")
	}
	if a.display.KeepVisible {
		add("F3", privacy+" · No")
	} else {
		add("F3", privacy+" · Sí")
	}
	if a.previews.source != nil {
		add("F4", enlarge)
		if _, ok := a.api.(model.MediaRecovery); ok && !a.opts.ReadOnly && !a.status.Demo {
			add("", "Con F2 activo, se consulta a tu móvil si faltan los datos de una foto o sticker en pantalla.")
		}
		if width >= 44 {
			add("Clic", "Abrir una foto o un sticker en concreto")
		}
		if p.graphics != nil || a.openPhoto != nil {
			add("1", "Ver al 100 % · Mover con las flechas")
			add("0", "Ajustar a la ventana")
		}
		if a.openPhoto != nil {
			if p.graphics == nil {
				add("", "F4 muestra la foto en una ventana de WhatsCLI.")
			} else {
				add("V", "Abrir la foto ampliada en una ventana de WhatsCLI")
			}
		}
	}
	keyWidth = 14
	add("", "")
	add("↑ ↓ o j k", "Elegir conversación")
	add("Ctrl+G", "Alternar chats y grupos")
	add("Intro o Tab", "Abrir el chat")
	add("/ o Ctrl+K", "Buscar un chat por nombre o identificador")
	add("Ctrl+F", "Buscar palabras en la conversación")
	add("RePág AvPág", "Desplazar el historial y cambiar de página")
	add("Ctrl+Fin", "Volver al mensaje más reciente")
	if !a.opts.ReadOnly {
		add("Ctrl+R", "Elegir un mensaje con ↑↓ para responder")
		add("Intro", "Enviar al destinatario visible")
		add("Ctrl+J", "Insertar un salto de línea")
		add("Ctrl+W / U", "Borrar una palabra o vaciar el campo")
		add("Ctrl+Y", "Recuperar un borrador de un envío fallido")
	}
	add("Esc", "Cancelar la acción o volver a la lista")
	add("Ctrl+P", "Ocultar o mostrar la pantalla")
	add("Ctrl+L", "Actualizar y reintentar las imágenes visibles")
	if a.opts.ReadOnly {
		add("Ctrl+C", "Salir")
		add("", "Solo lectura. Se conservan los contadores de mensajes.")
	} else {
		add("Ctrl+C", "Salir y descartar los borradores locales")
		add("", "")
		add("", "✓ Enviado   ✓✓ Entregado   ✓✓ en verde leído   ? Sin confirmar")
		add("", "Al abrir un chat solo se actualiza el contador local.")
		add("", "Comprueba el identificador de destino antes del envío.")
	}
	if a.selected.ID != "" {
		add("Destino", plain(a.selected.ID, false))
	}
	n := max(1, p.height-5)
	a.helpTop = max(0, min(a.helpTop, len(lines)-n))
	x := max(1, (p.width-width)/2)
	y := max(1, (p.height-min(n, len(lines))-3)/2)
	status := fmt.Sprintf("WhatsCLI %s   ·   Teclado y pantalla", plain(a.opts.Version, false))
	if cells(status) > width {
		status = "WhatsCLI · Teclado y pantalla"
	}
	p.put(x, y-1, width, status, p.accent)
	for i, entry := range lines[a.helpTop:min(len(lines), a.helpTop+n)] {
		left := x + entry.indent
		if entry.key != "" {
			p.put(x, y+1+i, 13, entry.key, p.name)
		}
		style := p.text
		if entry.key == "F2" && a.display.ShowMedia {
			style = p.accent
		} else if entry.key == "F3" && a.display.KeepVisible {
			style = p.warning
		}
		p.put(left, y+1+i, x+width-left, entry.action, style)
	}
	p.hints(p.height-1, "Esc Volver", "↑↓ Desplazar", "^P Ocultar", "^C Salir")
}
