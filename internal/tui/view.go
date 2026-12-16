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

var (
	sectionTitles = [2]string{"Chats", "Grupos"}

	footerListHints       = []hintSpec{makeHint("↑↓ Elegir"), makeHint("Intro Abrir"), makeHint("/ Buscar")}
	footerFindChatHints   = []hintSpec{makeHint("↑↓ Elegir"), makeHint("Intro Abrir"), makeHint("Esc Limpiar")}
	footerCopyHints       = []hintSpec{makeHint("^C Copiar"), makeHint("Esc Quitar"), makeHint("^P Ocultar"), makeHint("F1 Ayuda")}
	footerReplyHints      = []hintSpec{makeHint("^C Copiar"), makeHint("Esc Cancelar"), makeHint("↑↓ Elegir"), makeHint("Intro Responder"), makeHint("^P Ocultar"), makeHint("F1 Ayuda")}
	footerReadOnlyHints   = []hintSpec{makeHint("↑↓ Desplazar"), makeHint("Esc Volver")}
	footerPhotoDraftHints = []hintSpec{makeHint("Intro Enviar"), makeHint("^D Quitar foto"), makeHint("^V Pegar"), makeHint("F2 Fotos")}
	footerComposerHints   = []hintSpec{makeHint("Intro Enviar"), makeHint("^V Pegar"), makeHint("Esc Volver"), makeHint("^R Responder")}
	footerCommonHints     = []hintSpec{makeHint("^P Ocultar"), makeHint("F1 Ayuda"), makeHint("^C Salir")}
	footerPhotosHint      = []hintSpec{makeHint("F2 Fotos")}
	footerTailLongHints   = []hintSpec{makeHint("F3 Privacidad"), makeHint("^F Mensajes"), makeHint("^G Chats/grupos")}
	footerTailShortHints  = []hintSpec{makeHint("F3 Foco"), makeHint("^F Mensajes"), makeHint("^G Chats/grupos")}
)

func (a *app) cachedDayBounds(now time.Time) (int64, int64, int64) {
	nowUnix := now.Unix()
	if a.dayEnd > 0 && nowUnix >= a.dayStart && nowUnix < a.dayEnd {
		return a.dayStart, a.dayEnd, a.yestStart
	}
	a.dayStart, a.dayEnd = dayBounds(now)
	a.yestStart = time.Unix(a.dayStart, 0).AddDate(0, 0, -1).Unix()
	return a.dayStart, a.dayEnd, a.yestStart
}

func (a *app) cachedComposerLayout(d *draft, width int) ([]line, int, int) {
	if width == a.composerWidth && d.value == a.composerText && a.composerLines != nil {
		x, y := d.caret(a.composerLines)
		return a.composerLines, x, y
	}
	lines, col, row := d.layoutInto(a.composerLines, width)
	a.composerLines = lines
	a.composerText = d.value
	a.composerWidth = width
	return lines, col, row
}

func (a *app) tryFastComposerDraw(now time.Time) bool {
	st := &a.composerState
	if !st.valid || a.sync || a.hidden || a.blurred || a.help || a.revalidating ||
		a.window != nil || a.status.State == "loading" || !a.interactive() || a.opts.ReadOnly ||
		a.focus != composer || a.history.zoom != "" || a.history.selection.active() || a.clip.target != nil || a.previews.busy ||
		a.recovery.done != nil || a.recovery.after != nil {
		return false
	}
	p := a.p
	if p.reports != nil && !p.probed && a.display.ShowMedia {
		return false
	}
	w, h := p.screen.Size()
	if w != st.width || h != st.height || p.screen != st.screen || p.graphics != st.graphics {
		return false
	}
	if a.focus != st.focus || a.group != st.group || a.status != st.status || a.display != st.display ||
		a.notice != st.notice || a.noticeStyle != st.noticeStyle ||
		a.selected.ID != st.selectedID || a.selected.Name != st.selectedName ||
		a.selected.Group != st.selectedGroup || a.selected.Unread != st.selectedUnread ||
		a.selected.Timestamp != st.selectedTS {
		return false
	}
	hist := &a.history
	if hist.rev != st.historyRev || hist.scroll != st.historyScroll || len(hist.items) != st.historyLen ||
		len(hist.rows) != st.historyRows || hist.loading != st.historyLoading ||
		hist.zoom != st.historyZoom || len(hist.previews) != st.previewCount {
		return false
	}
	if a.chatsRev != st.chatsRev || len(a.chats[0].items) != st.chats0Len || len(a.chats[1].items) != st.chats1Len ||
		a.chats[0].top != st.chats0Top || a.chats[1].top != st.chats1Top {
		return false
	}
	nowUnix := now.Unix()
	if nowUnix >= st.dayEnd || (st.historyExpires > 0 && nowUnix >= st.historyExpires) {
		return false
	}
	if a.p.graphics != nil && (a.p.graphics.resized || a.p.graphics.upload != nil || a.p.graphics.render != nil) {
		return false
	}
	d := a.drafts[a.selected.ID]
	var empty draft
	if d == nil {
		d = &empty
	}
	if d.replyTo != st.replyTo || d.replyAt != st.replyAt || d.replyExpiry != st.replyExpiry ||
		d.photos != st.photos || d.pending != st.dPending || d.issue != st.dIssue || len(d.unsent) != st.dUnsentLen ||
		(d.value != "") != st.dHadValue || d.selecting != st.dSelecting {
		return false
	}
	if d.replyTo != "" && d.replyExpiry > 0 && d.replyExpiry <= nowUnix {
		return false
	}
	lines, col, row := a.cachedComposerLayout(d, st.inputWidth)
	count := min(len(lines), 4, max(1, p.height-9))
	if count != st.inputRows {
		return false
	}
	y0, y1 := st.inputY, st.inputY+count
	// Avoid mutating shared cluster tables if composer rows contain multi-rune clusters.
	for y := y0; y < y1; y++ {
		if p.prevRowCl[y] {
			return false
		}
	}
	l := a.layout
	x := l.mainX + 1
	p.beginRows(x, y0, y1)
	a.drawDraft(d, lines, count, col, row)
	if len(p.clusters) > 0 {
		// Composer just introduced a grapheme cluster; fall back to full draw so
		// cluster indices remain globally consistent.
		st.valid = false
		return false
	}
	p.showRows(y0, y1)
	return true
}

func (a *app) draw() {
	a.checkImageCopy()
	now := time.Now()
	if a.tryFastComposerDraw(now) {
		return
	}
	a.composerState.valid = false
	a.composerState.photos = draftPhotos{}
	p := a.p
	p.begin()
	if p.reports != nil && !p.probed && a.display.ShowMedia && a.interactive() && a.active() {
		p.probed = true
		p.tty.probe(p.protocol)
	}
	w, h := p.width, p.height
	a.layout = layout{tooSmall: w < 32 || h < 11}
	keepGraphics := false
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
		keepGraphics = a.display.ShowMedia && a.previews.source != nil
		if !a.drawZoom(now) {
			a.drawClient(now)
		}
	}
	if a.history.pruned {
		a.history.pruned = false
		a.previewCache.clear()
		if p.graphics != nil {
			p.graphics.purgeNext = true
		}
	}
	if p.graphics != nil {
		p.graphics.keepHidden = keepGraphics
	}
	if a.blurred {
		p.cursorX, p.cursorY = -1, -1
	}
	p.show(a.sync)
	a.sync = false
	a.loadVisiblePreview()
	a.scheduleRecovery(now)
	a.snapshotComposerFastState()
}

func (a *app) snapshotComposerFastState() {
	if a.hidden || a.blurred || a.help || a.revalidating || a.window != nil || a.status.State == "loading" ||
		!a.interactive() || a.opts.ReadOnly || a.focus != composer || a.history.zoom != "" ||
		a.layout.tooSmall || a.layout.mainWidth <= 0 || a.history.selection.active() || a.clip.target != nil || a.previews.busy ||
		a.recovery.done != nil || a.recovery.after != nil {
		return
	}
	d := a.drafts[a.selected.ID]
	var empty draft
	if d == nil {
		d = &empty
	}
	count := min(len(a.composerLines), 4, max(1, a.p.height-9))
	if a.composerLines == nil {
		count = 1
	}
	a.composerState = composerFastState{
		valid:          true,
		width:          a.p.width,
		height:         a.p.height,
		screen:         a.p.screen,
		graphics:       a.p.graphics,
		focus:          a.focus,
		selectedID:     a.selected.ID,
		selectedName:   a.selected.Name,
		selectedGroup:  a.selected.Group,
		selectedUnread: a.selected.Unread,
		selectedTS:     a.selected.Timestamp,
		group:          a.group,
		status:         a.status,
		display:        a.display,
		notice:         a.notice,
		noticeStyle:    a.noticeStyle,
		historyRev:     a.history.rev,
		historyScroll:  a.history.scroll,
		historyLen:     len(a.history.items),
		historyRows:    len(a.history.rows),
		historyLoading: a.history.loading,
		historyZoom:    a.history.zoom,
		previewCount:   len(a.history.previews),
		chatsRev:       a.chatsRev,
		chats0Len:      len(a.chats[0].items),
		chats1Len:      len(a.chats[1].items),
		chats0Top:      a.chats[0].top,
		chats1Top:      a.chats[1].top,
		replyTo:        d.replyTo,
		replyAt:        d.replyAt,
		replyExpiry:    d.replyExpiry,
		photos:         d.photos,
		dPending:       d.pending,
		dIssue:         d.issue,
		dUnsentLen:     len(d.unsent),
		dHadValue:      d.value != "",
		dSelecting:     d.selecting,
		inputY:         a.layout.inputY,
		inputRows:      count,
		inputWidth:     a.layout.inputWidth,
		bodyRows:       a.layout.bodyRows,
		dayEnd:         a.dayEnd,
		historyExpires: a.history.expires,
	}
}

func (a *app) drawClient(now time.Time) {
	p, l := a.p, &a.layout
	w, h := p.width, p.height
	todayStart, todayEnd, yestStart := a.cachedDayBounds(now)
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
	} else {
		// In the compact sidebar a previous history selection is invisible.
		a.history.selection = textRange{}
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
		p.input(3, 2, width-4, &a.search)
	} else if a.search.value != "" {
		p.put(1, 2, 2, "/ ", p.name)
		p.putElided(3, 2, width-4, a.search.value, p.name)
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
		case d.value != "" || d.photos[0] != nil:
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
	p.putElided(2, y, x-3, chatName(chat), nameStyle)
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
	hc := &a.headerCache
	if hc.rawID != chat.ID || hc.rawName != chat.Name {
		hc.rawID, hc.rawName = chat.ID, chat.Name
		hc.cleanName, hc.cleanID = chatName(chat), identifier(chat)
	}
	name, id := hc.cleanName, hc.cleanID
	if id == name {
		p.putElided(x, 0, end-x, name, p.bold)
		return
	}
	idMax := max(10, end-x-9)
	idW := min(cells(id), idMax)
	nameMax := end - x - idW - 3
	x = p.putElided(x, 0, nameMax, name, p.bold)
	p.putElided(x+2, 0, min(idMax, end-x-2), id, p.muted)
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
	lines, col, row := a.cachedComposerLayout(d, l.inputWidth)
	count := min(len(lines), 4, max(1, p.height-9))
	info := ""
	infoStyle := p.warning
	switch {
	case a.focus == selectReply && a.opts.ReadOnly:
		info, infoStyle = "Elige con ↑↓ y copia con Ctrl+C", p.accent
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
		info, infoStyle = a.replyBanner(d, now.Unix())
	}
	l.inputY = p.height - 2 - count
	rule := l.inputY - 1
	if info != "" {
		p.putElided(x, rule, width, info, infoStyle)
		rule--
	}
	if d.photos[0] != nil && a.focus != findText && !a.opts.ReadOnly {
		rule = a.drawDraftPhotos(d.photos, rule)
	}
	l.bodyRows = rule - 2
	p.rule(l.mainX, rule, l.mainWidth)
	if l.sidebar > 0 {
		p.putRune(l.sidebar, rule, '├', p.line)
	}
	y := l.inputY
	if a.focus == findText {
		p.put(x, y, 2, "/ ", p.accent)
		p.input(x+2, y, l.inputWidth, &a.history.search)
		return
	}
	if a.opts.ReadOnly {
		p.putElided(x, y, width, "Solo lectura · Ctrl+F busca mensajes", p.muted)
		return
	}
	a.drawDraft(d, lines, count, col, row)
}

func (a *app) drawDraft(d *draft, lines []line, count, col, row int) {
	p, l := a.p, a.layout
	x, y := l.mainX+1, l.inputY
	// Keep the viewport still while selecting within the visible rows.
	start := min(row, len(lines)-count, max(a.composerStart, row-count+1))
	a.composerStart = start
	promptStyle := p.muted
	var lo, hi int
	if a.focus == composer {
		promptStyle = p.accent
		p.cursorX, p.cursorY = x+2+col, y+row-start
		lo, hi = d.bounds()
	}
	p.putRune(x, y, '›', promptStyle)
	if d.value == "" {
		hint := "Intro para escribir"
		if a.focus == composer {
			hint = "Escribe un mensaje…"
			if d.photos[0] != nil {
				hint = "Añade un pie de foto…"
				if d.photos[1] != nil {
					hint = "Pie para la primera foto…"
				}
			}
		} else if a.selected.ID == "" {
			hint = "Selecciona un chat"
		}
		p.put(x+2, y, l.inputWidth, hint, p.muted)
		return
	}
	for i, ln := range lines[start : start+count] {
		if lo == hi {
			p.put(x+2, y+i, l.inputWidth+1, ln.text, p.text)
			continue
		}
		next := start + i + 1
		gap := next < len(lines) && lines[next].start > ln.start+len(ln.text)
		p.putLine(x+2, y+i, l.inputWidth+1, ln, p.text, lo, hi, gap)
	}
}

func (a *app) replyBanner(d *draft, now int64) (string, styleID) {
	const expired = "Mensaje caducado. Esc cancela la respuesta."
	if d.replyExpiry > 0 && d.replyExpiry <= now {
		return expired, a.p.warning
	}
	for _, m := range a.history.items {
		if m.ID != d.replyTo {
			continue
		}
		if m.ExpiresAt > 0 && m.ExpiresAt <= now {
			return expired, a.p.warning
		}
		if m.Kind == "deleted" {
			return "Mensaje eliminado. Esc cancela la respuesta.", a.p.warning
		}
		return "↳ " + sender(m, a.selected) + "  " + plain(m.Text, false), a.p.name
	}
	return "↳ " + time.Unix(d.replyAt, 0).Format("02/01/2006 15:04"), a.p.name
}

func (a *app) drawFooter() {
	p := a.p
	y := p.height - 1
	if a.clip.target != nil {
		p.putElided(1, y, p.width-2, "Pegando… · Esc Cancelar", p.accent)
		return
	}
	if a.notice != "" {
		p.putElided(1, y, p.width-2, a.notice, a.noticeStyle)
		return
	}
	if a.status.State == "error" && a.status.Detail != "" {
		p.putElided(1, y, p.width-2, plain(a.status.Detail, false), p.warning)
		return
	}
	if a.hasSelection() {
		hints := footerCopyHints
		if a.focus == selectReply && !a.history.selection.active() {
			hints = footerReplyHints
			if a.opts.ReadOnly {
				hints = hints[:3]
			}
		}
		p.hintSpecsFrom(1, y, hints)
		return
	}
	// Leave room for privacy and help even when the contextual shortcuts
	// change. Use precomputed static hint specs with zero per-frame allocations.
	var actions []hintSpec
	switch {
	case a.focus == list:
		actions = footerListHints
	case a.focus == findChat:
		actions = footerFindChatHints
	case a.focus == findText || a.opts.ReadOnly:
		actions = footerReadOnlyHints
	case a.drafts[a.selected.ID] != nil && a.drafts[a.selected.ID].photos[0] != nil:
		x := p.hintSpecsFrom(1, y, footerPhotoDraftHints)
		p.hintSpecsFrom(x, y, footerCommonHints)
		return
	default:
		actions = footerComposerHints
	}
	if p.width < 100 {
		// Two-column gaps on compact screens. Keep the three common
		// shortcuts reachable even in the narrowest conversation.
		room := p.width - 1 - len("^P Ocultar  F1 Ayuda  ^C Salir")
		for i, action := range actions {
			room -= action.width + 2
			if room < 0 {
				actions = actions[:i]
				break
			}
		}
	}
	x := p.hintSpecsFrom(1, y, actions)
	x = p.hintSpecsFrom(x, y, footerCommonHints)
	if a.previews.source != nil && !a.layout.media {
		x = p.hintSpecsFrom(x, y, footerPhotosHint)
	}
	if x+13 > p.width {
		p.hintSpecsFrom(x, y, footerTailShortHints)
	} else {
		p.hintSpecsFrom(x, y, footerTailLongHints)
	}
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
	if !a.opts.ReadOnly {
		add("Intro", "Enviar al destinatario visible")
		add("Ctrl+J", "Insertar un salto de línea")
	}
	add("Ctrl+V", "Pegar en el campo activo sin enviar")
	if _, ok := a.api.(model.ImageSender); ok && !a.opts.ReadOnly {
		add("F5", "Pegar solo una imagen · Hasta 4 por borrador")
		add("Ctrl+D", "Quitar la última foto · Ctrl+U vacía el borrador")
	}
	if a.previews.source != nil {
		add("", "Con F2 activo, Ctrl+C copia la foto ampliada o elegida con Ctrl+R.")
	}
	add("Ctrl+A", "Seleccionar todo el texto del campo")
	add("Mayús+flechas", "Seleccionar texto · También con Mayús+Inicio o Fin")
	add("Arrastrar", "Seleccionar texto del campo o del historial")
	add("Doble clic", "Seleccionar una palabra · Triple clic para todo el mensaje o campo")
	add("Ctrl+C", "Copiar la selección · Esc la quita")
	if a.opts.ReadOnly {
		add("Ctrl+R", "Elegir con ↑↓ un mensaje para copiar con Ctrl+C")
	} else {
		add("Ctrl+R", "Elegir con ↑↓ · Ctrl+C copia e Intro responde")
	}
	add("", "También puedes usar Ctrl+Ins para copiar y Mayús+Ins para pegar.")
	add("RePág AvPág", "Desplazar el historial y cambiar de página")
	add("Ctrl+Fin", "Volver al mensaje más reciente")
	if !a.opts.ReadOnly {
		add("Ctrl+W / U", "Borrar una palabra o vaciar el campo")
		add("Ctrl+Y", "Recuperar un borrador de un envío fallido")
	}
	add("Esc", "Cancelar la acción o volver a la lista")
	add("Ctrl+P", "Ocultar o mostrar la pantalla")
	add("Ctrl+L", "Actualizar y reintentar las imágenes visibles")
	if a.opts.ReadOnly {
		add("Ctrl+C", "Salir si no hay selección")
		add("", "Solo lectura. Se conservan los contadores de mensajes.")
	} else {
		add("Ctrl+C", "Sin selección, salir y descartar los borradores")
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
