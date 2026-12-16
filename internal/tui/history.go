package tui

import (
	"image"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/rivo/uniseg"
)

// A row points into one sanitized message. Offsets avoid retaining a string
// header and pointers per line, even for pathological batches of newlines.
// Negative starts designate a divider or a row in a media preview.
type row struct{ item, start, end int32 }

const (
	dateRow    = -1
	previewRow = -2
)

type clockBytes [5]byte

// Only the current page is retained. The cursor trail only contains opaque
// tokens. Wrapped rows are reused across keystrokes, scrolls and notifications
// for other chats.
type timeline struct {
	cursor
	search         editor
	items          []model.Message
	bodies         []string
	clocks         []clockBytes
	authors        []string
	authorCells    []int
	authorWidth    int
	authorChatID   string
	authorChatName string
	authorGroup    bool
	rows           []row
	width, scroll  int // lines above the end of the page
	loading, toTop bool
	reply          string
	selection      textRange
	anchorID       string
	anchorOffset   int32
	anchorPreview  int32
	expires        int64
	rev            uint64
	pruned         bool
	previews       map[string]*preview
	previewHeight  int
	previewCell    image.Point
	monochrome     bool
	shown          []imageArea
	zoom           string
	zoomTile       imageTile
	detail         imageDetail
}

func (h *timeline) saveAnchor() {
	if i := len(h.rows) - h.scroll - 1; h.scroll > 0 && i >= 0 {
		r := h.rows[i]
		h.anchorID, h.anchorOffset = h.items[r.item].ID, r.start
		h.anchorPreview = 0
		if r.start == previewRow {
			// Collapse back to the caption when previews are disabled.
			h.anchorOffset = int32(len(h.bodies[r.item]))
			h.anchorPreview = r.end + 1
		}
	}
}

func (h *timeline) invalidate() {
	h.saveAnchor()
	h.selection = textRange{}
	h.rows, h.bodies, h.clocks, h.authors, h.authorCells = nil, nil, nil, nil, nil
	h.width, h.authorWidth, h.expires = 0, 0, 0
	h.rev++
}

// invalidateLayout drops only width/preview-dependent rows while preserving
// already-sanitized bodies, clocks, and authors across resizes and F2 toggles.
func (h *timeline) invalidateLayout() {
	h.saveAnchor()
	if cap(h.rows) <= 4096 {
		h.rows = h.rows[:0]
	} else {
		h.rows = nil
	}
	h.width = 0
	h.rev++
}

func sameVisualMessage(a, b model.Message) bool {
	return a.ID == b.ID && a.ChatID == b.ChatID && a.Timestamp == b.Timestamp &&
		a.Kind == b.Kind && a.Text == b.Text && a.ReplyTo == b.ReplyTo &&
		a.Edited == b.Edited && a.ExpiresAt == b.ExpiresAt &&
		a.MediaMissing == b.MediaMissing && a.FromMe == b.FromMe &&
		a.SenderID == b.SenderID && a.Sender == b.Sender
}

func (h *timeline) set(page model.Messages) {
	h.loading, h.next = false, page.Next
	if slices.Equal(h.items, page.Items) {
		return
	}
	// Fast path 1: only non-layout fields changed (e.g. delivery/read receipts).
	if len(h.items) == len(page.Items) && len(h.items) > 0 {
		visualSame := true
		for i := range h.items {
			if !sameVisualMessage(h.items[i], page.Items[i]) {
				visualSame = false
				break
			}
		}
		if visualSame {
			h.items = page.Items
			h.rev++
			return
		}
	}
	// Fast path 2: pure tail append at the same layout width (incoming live messages).
	if h.width > 0 && len(h.items) > 0 && len(page.Items) > len(h.items) && len(h.bodies) == len(h.items) {
		prefixSame := true
		for i := range h.items {
			if !sameVisualMessage(h.items[i], page.Items[i]) {
				prefixSame = false
				break
			}
		}
		if prefixSame {
			oldLen := len(h.items)
			h.items = page.Items
			nowUnix := time.Now().Unix()
			if h.expires == 0 || h.expires > nowUnix {
				h.appendTail(oldLen, nowUnix)
				h.rev++
				return
			}
		}
	}
	h.invalidate()
	h.items = page.Items
	h.prunePreviews()
}

func (h *timeline) appendTail(from int, nowUnix int64) {
	var prevStart, prevEnd int64
	hasPrev := false
	for j := from - 1; j >= 0; j-- {
		m := h.items[j]
		if m.ExpiresAt > 0 && m.ExpiresAt <= nowUnix {
			continue
		}
		prevStart, prevEnd = dayBounds(time.Unix(m.Timestamp, 0))
		hasPrev = true
		break
	}
	oldRows := len(h.rows)
	h.bodies = slices.Grow(h.bodies, len(h.items)-from)
	for i := from; i < len(h.items); i++ {
		m := h.items[i]
		if m.ExpiresAt > 0 && m.ExpiresAt <= nowUnix {
			h.bodies = append(h.bodies, "")
			continue
		}
		if m.ExpiresAt > 0 && (h.expires == 0 || m.ExpiresAt < h.expires) {
			h.expires = m.ExpiresAt
		}
		if !hasPrev || m.Timestamp < prevStart || m.Timestamp >= prevEnd {
			h.rows = append(h.rows, row{item: int32(i), start: dateRow})
			prevStart, prevEnd = dayBounds(time.Unix(m.Timestamp, 0))
			hasPrev = true
		}
		body := formatBody(m)
		h.bodies = append(h.bodies, body)
		h.appendWrapped(int32(i), body, h.width, false)
		if h.previewHeight > 0 && !m.MediaMissing && (m.Kind == "image" || m.Kind == "sticker") {
			h.appendPreview(i, h.width, false)
		}
	}
	if h.clocks != nil {
		h.clocks = slices.Grow(h.clocks, len(h.items)-from)
		for i := from; i < len(h.items); i++ {
			h.clocks = append(h.clocks, formatHHMM(h.items[i].Timestamp))
		}
	}
	if h.authors != nil {
		// Force lazy recompute on next ensureLabels (keeps authorWidth check clean).
		h.authors, h.authorCells = nil, nil
	}
	if h.scroll > 0 {
		h.scroll += len(h.rows) - oldRows
	}
}

func formatBody(m model.Message) string {
	if m.Kind == "deleted" {
		return "Mensaje eliminado"
	}
	body := plain(m.Text, true)
	if m.ReplyTo != "" && m.Edited {
		return replyPrefix + body + editedSuffix
	}
	if m.ReplyTo != "" {
		return replyPrefix + body
	}
	if m.Edited {
		return body + editedSuffix
	}
	return body
}

func dayBounds(t time.Time) (start, end int64) {
	y, m, d := t.Date()
	s := time.Date(y, m, d, 0, 0, 0, 0, t.Location())
	return s.Unix(), s.AddDate(0, 0, 1).Unix()
}

func formatHHMM(ts int64) clockBytes {
	t := time.Unix(ts, 0)
	hh, mm, _ := t.Clock()
	return clockBytes{
		byte('0' + hh/10), byte('0' + hh%10), ':',
		byte('0' + mm/10), byte('0' + mm%10),
	}
}

func formatDDMM(t time.Time) clockBytes {
	_, m, d := t.Date()
	return clockBytes{
		byte('0' + d/10), byte('0' + d%10), '/',
		byte('0' + int(m)/10), byte('0' + int(m)%10),
	}
}

func (h *timeline) prepare(width, height int, now time.Time) {
	width = max(2, width)
	nowUnix := now.Unix()
	expired := h.expires > 0 && h.expires <= nowUnix
	if h.width != width || expired {
		if expired {
			h.invalidate()
		} else {
			h.invalidateLayout()
		}
		h.width = width
		reuseBodies := len(h.bodies) == len(h.items) && !expired
		if !reuseBodies {
			h.bodies = make([]string, len(h.items))
		}
		n := len(h.items) * 2
		for _, m := range h.items {
			if len(m.Text) > 64 {
				n += strings.Count(m.Text, "\n") + len(m.Text)/width
			}
		}
		if cap(h.rows) >= n {
			h.rows = h.rows[:0]
		} else {
			h.rows = make([]row, 0, n)
		}
		var prevStart, prevEnd int64
		hasPrev := false
		for i, m := range h.items {
			if m.ExpiresAt > 0 && m.ExpiresAt <= nowUnix {
				if _, had := h.previews[m.ID]; had {
					delete(h.previews, m.ID)
					h.pruned = true
				}
				continue
			}
			if m.ExpiresAt > 0 && (h.expires == 0 || m.ExpiresAt < h.expires) {
				h.expires = m.ExpiresAt
			}
			if !hasPrev || m.Timestamp < prevStart || m.Timestamp >= prevEnd {
				h.rows = append(h.rows, row{item: int32(i), start: dateRow})
				if h.anchorID == m.ID && h.anchorOffset == dateRow {
					h.scroll = -len(h.rows)
				}
				prevStart, prevEnd = dayBounds(time.Unix(m.Timestamp, 0))
				hasPrev = true
			}
			var body string
			if reuseBodies {
				body = h.bodies[i]
			} else {
				body = formatBody(m)
				h.bodies[i] = body
			}
			anchored := h.anchorID != "" && m.ID == h.anchorID
			h.appendWrapped(int32(i), body, width, anchored)
			if h.previewHeight > 0 && !m.MediaMissing && (m.Kind == "image" || m.Kind == "sticker") {
				h.appendPreview(i, width, anchored)
			}
		}
		if h.scroll < 0 {
			h.scroll += len(h.rows)
		}
		h.anchorID = ""
	}
	if h.toTop {
		h.scroll = len(h.rows) - height
		h.toTop = false
	}
	h.scroll = min(max(0, len(h.rows)-height), max(0, h.scroll))
}

func (h *timeline) appendWrapped(item int32, text string, width int, hasAnchor bool) {
	rows := h.rows
	n := len(text)
	start, i, col, breakAt := 0, 0, 0, 0
	state := -1
	anchorOffset := h.anchorOffset
	for i < n {
		// Tight inner ASCII scan while strictly under line width.
		if state == -1 && col < width {
			for i < n && col < width {
				b := text[i]
				if b >= ' ' && b <= '~' {
					if i+1 < n && text[i+1] >= utf8.RuneSelf && text[i+1] != 0xc3 {
						break
					}
					i++
					col++
					if b == ' ' && i-start > 1 {
						breakAt = i
					}
					continue
				}
				break
			}
			if i >= n {
				break
			}
		}
		b := text[i]
		if b == '\n' {
			rows = append(rows, row{item, int32(start), int32(i)})
			if hasAnchor && int32(start) <= anchorOffset {
				h.scroll = -len(rows)
			}
			i++
			// Fast-track consecutive blank lines without per-row append overhead.
			if !hasAnchor && i < n && text[i] == '\n' {
				j := i
				for j < n && text[j] == '\n' {
					j++
				}
				run := j - i
				oldLen := len(rows)
				rows = slices.Grow(rows, run)[:oldLen+run]
				dst := rows[oldLen : oldLen+run]
				base := int32(i)
				for k := range dst {
					pos := base + int32(k)
					dst[k] = row{item, pos, pos}
				}
				i = j
			}
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		var step, w, next int
		var isSpace bool
		if b < utf8.RuneSelf {
			if b >= ' ' && b <= '~' && (i+1 == n || text[i+1] < utf8.RuneSelf || text[i+1] == 0xc3 || text[i+1] == 0xf0) {
				step, w, next = 1, 1, -1
				isSpace = b == ' '
			} else if _, sz, ok := nextSafeSingleCell(text, i); ok && canFollowDirectly(text, i+sz) {
				step, w, next = sz, 1, -1
				isSpace = b == ' '
			} else {
				var g string
				g, _, w, next = uniseg.FirstGraphemeClusterInString(text[i:], state)
				step = len(g)
				isSpace = g == " "
			}
		} else if b == 0xc3 && i+1 < n && text[i+1]&0xc0 == 0x80 && (i+2 == n || text[i+2] < utf8.RuneSelf || text[i+2] == 0xc3 || text[i+2] == 0xf0) {
			step, w, next = 2, 1, -1
		} else if _, sz, ok := nextSafeSingleCell(text, i); ok && canFollowDirectly(text, i+sz) {
			step, w, next = sz, 1, -1
		} else {
			var g string
			g, _, w, next = uniseg.FirstGraphemeClusterInString(text[i:], state)
			step = len(g)
			isSpace = g == " "
		}
		if isSpace && col == width {
			rows = append(rows, row{item, int32(start), int32(i)})
			if hasAnchor && int32(start) <= anchorOffset {
				h.scroll = -len(rows)
			}
			i += step
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		if w+col > width && i > start {
			if breakAt > start {
				i = breakAt
			}
			rows = append(rows, row{item, int32(start), int32(i)})
			if hasAnchor && int32(start) <= anchorOffset {
				h.scroll = -len(rows)
			}
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		i += step
		col += w
		state = next
		if isSpace && i-start > 1 {
			breakAt = i
		}
	}
	rows = append(rows, row{item, int32(start), int32(n)})
	if hasAnchor && int32(start) <= anchorOffset {
		h.scroll = -len(rows)
	}
	h.rows = rows
}

func (h *timeline) ensureLabels(chat model.Chat, nameWidth int) {
	if len(h.clocks) != len(h.items) {
		h.clocks = make([]clockBytes, len(h.items))
		var lastMin int64 = -1
		var lastClk clockBytes
		for i, m := range h.items {
			minBucket := m.Timestamp / 60
			if minBucket == lastMin {
				h.clocks[i] = lastClk
			} else {
				lastClk = formatHHMM(m.Timestamp)
				lastMin = minBucket
				h.clocks[i] = lastClk
			}
		}
	}
	if len(h.authors) == len(h.items) && h.authorWidth == nameWidth &&
		h.authorChatID == chat.ID && h.authorChatName == chat.Name && h.authorGroup == chat.Group {
		return
	}
	h.authorWidth = nameWidth
	h.authorChatID = chat.ID
	h.authorChatName = chat.Name
	h.authorGroup = chat.Group
	h.authors = make([]string, len(h.items))
	h.authorCells = make([]int, len(h.items))
	var dmAuthor string
	var dmCells int
	dmCached := false
	type authorKey struct{ id, name string }
	type authorVal struct {
		label string
		cells int
	}
	var groupCache map[authorKey]authorVal
	if chat.Group {
		groupCache = make(map[authorKey]authorVal, 16)
	}
	for i, m := range h.items {
		if m.FromMe {
			h.authors[i] = "Tú"
			h.authorCells[i] = 2
			continue
		}
		if !chat.Group && chat.Name != "" {
			if !dmCached {
				dmAuthor = authorLabel(m, chat, nameWidth)
				dmCells = cells(dmAuthor)
				dmCached = true
			}
			h.authors[i] = dmAuthor
			h.authorCells[i] = dmCells
			continue
		}
		if groupCache != nil {
			key := authorKey{m.SenderID, m.Sender}
			if cached, ok := groupCache[key]; ok {
				h.authors[i] = cached.label
				h.authorCells[i] = cached.cells
				continue
			}
			a := authorLabel(m, chat, nameWidth)
			c := cells(a)
			groupCache[key] = authorVal{a, c}
			h.authors[i] = a
			h.authorCells[i] = c
			continue
		}
		a := authorLabel(m, chat, nameWidth)
		h.authors[i] = a
		h.authorCells[i] = cells(a)
	}
}

func (h *timeline) content(r row) string { return h.bodies[r.item][r.start:r.end] }

func (h *timeline) revealReply(height int) {
	target := int32(-1)
	for i := range h.items {
		if h.items[i].ID == h.reply {
			target = int32(i)
			break
		}
	}
	if target < 0 {
		return
	}
	// h.rows is ordered monotonically by r.item; binary search in O(log R).
	i := sort.Search(len(h.rows), func(j int) bool {
		return h.rows[j].item >= target
	})
	for ; i < len(h.rows) && h.rows[i].item == target; i++ {
		if h.rows[i].start >= 0 {
			h.scroll = min(len(h.rows)-i-1, max(h.scroll, len(h.rows)-i-height))
			return
		}
	}
}

func formatDayLabel(buf *[10]byte, ts, todayStart, todayEnd, yestStart int64) []byte {
	if ts >= todayStart && ts < todayEnd {
		buf[0], buf[1], buf[2] = 'H', 'o', 'y'
		return buf[:3]
	}
	if ts >= yestStart && ts < todayStart {
		buf[0], buf[1], buf[2], buf[3] = 'A', 'y', 'e', 'r'
		return buf[:4]
	}
	y, m, d := time.Unix(ts, 0).Date()
	buf[0] = byte('0' + d/10)
	buf[1] = byte('0' + d%10)
	buf[2] = '/'
	buf[3] = byte('0' + int(m)/10)
	buf[4] = byte('0' + int(m)%10)
	buf[5] = '/'
	buf[6] = byte('0' + (y/1000)%10)
	buf[7] = byte('0' + (y/100)%10)
	buf[8] = byte('0' + (y/10)%10)
	buf[9] = byte('0' + y%10)
	return buf[:]
}

func identifier(chat model.Chat) string {
	id := plain(chat.ID, false)
	if user, ok := strings.CutSuffix(id, "@s.whatsapp.net"); ok {
		return "+" + user
	}
	return id
}

func chatName(chat model.Chat) string {
	if name := strings.TrimSpace(plain(chat.Name, false)); name != "" {
		return name
	}
	return identifier(chat)
}

func sender(m model.Message, chat model.Chat) string {
	if m.FromMe {
		return "Tú"
	}
	name := strings.TrimSpace(plain(m.Sender, false))
	if !chat.Group && chat.Name != "" {
		name = chatName(chat)
	}
	if name == "" || strings.EqualFold(name, "Tú") {
		if m.SenderID == "" {
			return "Contacto"
		}
		return identifier(model.Chat{ID: m.SenderID})
	}
	return name
}

// Shorten a long contact name to the first word on every message. The full
// name and independent recipient identifier remain in the conversation header.
func authorLabel(m model.Message, chat model.Chat, width int) string {
	name := sender(m, chat)
	if !chat.Group && cells(name) > width {
		if first, _, ok := strings.Cut(name, " "); ok && cells(first) <= width && !strings.EqualFold(first, "Tú") {
			return first
		}
	}
	return elide(name, width)
}

func (p *painter) receipt(x, y int, state string) {
	switch state {
	case "read":
		p.putRune(x, y, '✓', p.accent)
		p.putRune(x+1, y, '✓', p.accent)
	case "delivered":
		p.putRune(x, y, '✓', p.muted)
		p.putRune(x+1, y, '✓', p.muted)
	case "sent":
		p.putRune(x+1, y, '✓', p.muted)
	case "pending":
		p.putRune(x+1, y, '…', p.muted)
	case "failed":
		p.putRune(x+1, y, '!', p.warning)
	case "unknown":
		p.putRune(x+1, y, '?', p.warning)
	}
}

func (a *app) drawHistory(now time.Time, todayStart, todayEnd, yestStart int64) {
	p, l, h := a.p, a.layout, &a.history
	h.shown = h.shown[:0]
	x, w := l.mainX+1, l.mainWidth-2
	nameWidth := max(5, min(15, w/7))
	bodyX := x + 7 + nameWidth + 2
	bodyWidth := x + w - bodyX
	previewHeight := 0
	if a.display.ShowMedia && a.previews.source != nil {
		previewHeight = min(12, max(2, l.bodyRows*2/5))
	}
	cell := h.previewCell
	if p.graphics == nil || previewHeight == 0 {
		cell = image.Point{}
	} else if cell == (image.Point{}) || p.graphics.resized ||
		p.graphics.reported != (image.Point{}) && p.graphics.reported != cell {
		cell = p.graphics.cellSize()
		if cell == (image.Point{}) {
			cell = image.Pt(10, 20)
		}
	}
	if h.previewHeight != previewHeight || h.previewCell != cell || h.monochrome != p.monochrome {
		h.invalidateLayout()
		h.previewHeight, h.previewCell, h.monochrome = previewHeight, cell, p.monochrome
		if previewHeight > 0 {
			a.hydrateHistoryPreviews()
		}
	}
	h.prepare(bodyWidth, l.bodyRows, now)
	showReply := a.focus == selectReply && !h.selection.active() && a.drag.kind != dragHistory
	if showReply {
		h.revealReply(l.bodyRows)
	}
	if len(h.rows) == 0 {
		text := "Aún no hay mensajes en este chat"
		switch {
		case h.loading || a.searchAt != nil:
			text = "Buscando…"
		case a.selected.ID == "" && a.search.value != "":
			text = "No hay conversaciones con ese nombre"
		case a.selected.ID == "" && !a.status.Synced && !a.status.Demo:
			text = "Esperando la sincronización de WhatsApp…"
		case a.selected.ID == "":
			text = "No hay conversaciones disponibles"
		case h.search.value != "":
			text = "No hay mensajes que coincidan"
		}
		text = elide(text, w)
		p.put(x+(w-cells(text))/2, 2+l.bodyRows/2, w, text, p.muted)
		return
	}
	h.ensureLabels(a.selected, nameWidth)
	end := len(h.rows) - h.scroll
	start := max(0, end-l.bodyRows)
	y := 2 + max(0, l.bodyRows-end)
	var dateBuf [10]byte
	for _, r := range h.rows[start:end] {
		m := h.items[r.item]
		if r.start == dateRow {
			label := formatDayLabel(&dateBuf, m.Timestamp, todayStart, todayEnd, yestStart)
			lw := len(label)
			mid := x + (w-lw)/2
			p.rule(mid-5, y, 4)
			p.putASCII(mid, y, w, label, p.muted)
			p.rule(mid+lw+1, y, 4)
			y++
			continue
		}
		style := p.text
		if m.Kind == "deleted" {
			style = p.mutedItalic
		}
		if showReply && m.ID == h.reply {
			style = p.active
			p.fill(bodyX, y, bodyWidth, ' ', style)
			p.putRune(x-1, y, '▌', p.accent)
		}
		if m.Kind == "image" || m.Kind == "sticker" {
			a.layout.media = true
		}
		if r.start == previewRow {
			entry := h.previews[m.ID]
			if entry != nil {
				entry.visible = true
			}
			if entry.ready() {
				// Lazily rasterize text-terminal half-block tiles only when visible.
				if (p.graphics == nil || entry.native == nil) && entry.image != nil {
					need := entry.tile.cols * entry.tile.rows
					if len(entry.tile.cells) != need || entry.tile.mono != p.monochrome {
						cols, rows := inlineBounds(entry.message.Kind, h.width, h.previewHeight)
						entry.tile.resize(entry, cols, rows, p.monochrome)
					}
				}
				h.addArea(m.ID, bodyX, y, entry.tile.cols)
				p.imageRow(bodyX, y, entry, &entry.tile, int(r.end))
			} else {
				p.previewLabel(bodyX, y, bodyWidth, entry)
			}
			y++
			continue
		}
		if r.start == 0 {
			clk := h.clocks[r.item]
			p.putASCII(x, y, 5, clk[:], p.muted)
			nameStyle := p.name
			if m.FromMe {
				p.receipt(bodyX-7, y, m.Status)
				nameStyle = p.accent
			}
			p.put(bodyX-2-h.authorCells[r.item], y, nameWidth, h.authors[r.item], nameStyle)
		}
		content := h.content(r)
		right := bodyX
		if h.selection.active() {
			lo, hi := h.selectedBounds(int(r.item))
			body := h.bodies[r.item]
			gap := int(r.end) < len(body) && body[r.end] == '\n'
			right = p.putLine(bodyX, y, bodyWidth, line{content, int(r.start)}, style, lo, hi, gap)
		} else {
			right = p.put(bodyX, y, bodyWidth, content, style)
		}
		if previewHeight > 0 && m.MediaMissing && int(r.end) == len(h.bodies[r.item]) {
			note, noteW := a.missingMediaNote(m, now)
			if left := bodyX + bodyWidth - right; left >= noteW {
				p.put(right, y, left, note, p.mutedItalic)
			}
		}
		y++
	}
	// Keep successful previews for this page. A failed download gets one
	// fresh attempt when its row comes back into view, never on every redraw.
	for id, entry := range h.previews {
		if !entry.visible {
			if entry.err != nil {
				delete(h.previews, id)
			}
			entry.upgradeFailed = false
		}
		entry.visible = false
	}
}

func (a *app) scrollHint(x, y, width int, style styleID) {
	p := a.p
	right := x + width - 1
	if a.history.scroll != 0 || a.history.current() != "" {
		const hint = " ↓ Ctrl+Fin "
		const hintCells = 12
		right -= hintCells
		p.put(right, y, hintCells, hint, style)
		right--
	}
	left := x + 2
	if a.display.KeepVisible {
		if left+18 <= right {
			left = p.put(left, y, 18, " Visible sin foco ", p.warning) + 1
		} else {
			left = p.put(left, y, 12, " F3 Visible ", p.warning) + 1
		}
	}
	if !a.layout.media || a.previews.source == nil {
		return
	}
	if !a.display.ShowMedia {
		if left+14 <= right {
			p.put(left, y, 14, " F2 Ver fotos ", p.muted)
		}
		return
	}
	if left+18 <= right && (len(a.history.shown) == 0 || left+31 <= right) {
		left = p.put(left, y, 18, " F2 Ocultar fotos ", p.accent) + 1
	}
	if len(a.history.shown) != 0 && left+12 <= right {
		const windowHint = " F4 Ampliar en ventana "
		if p.graphics == nil && a.openPhoto != nil && left+len(windowHint) <= right {
			p.put(left, y, len(windowHint), windowHint, p.accent)
			return
		}
		p.put(left, y, 12, " F4 Ampliar ", p.accent)
	}
}
