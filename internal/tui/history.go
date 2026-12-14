package tui

import (
	"slices"
	"strings"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

type row struct {
	item int
	line
	date bool
}

// Only the current page is retained. The cursor trail only contains opaque
// tokens. Wrapped rows are reused across keystrokes, scrolls and notifications
// for other chats.
type timeline struct {
	cursor
	search         editor
	items          []model.Message
	rows           []row
	width, scroll  int // lines above the end of the page
	loading, toTop bool
	reply          string
	anchorID       string
	anchorOffset   int
}

func (h *timeline) invalidate() {
	if i := len(h.rows) - h.scroll - 1; h.scroll > 0 && i >= 0 {
		r := h.rows[i]
		h.anchorID, h.anchorOffset = h.items[r.item].ID, r.start
	}
	h.rows, h.width = nil, 0
}

func (h *timeline) set(page model.Messages) {
	h.loading, h.next = false, page.Next
	if !slices.Equal(h.items, page.Items) {
		h.invalidate()
		h.items = page.Items
	}
}

func (h *timeline) prepare(width, height int, now time.Time) {
	if h.width != width {
		h.invalidate()
		h.width = width
		var previous time.Time
		for i, m := range h.items {
			if m.ExpiresAt > 0 && m.ExpiresAt <= now.Unix() {
				continue
			}
			when := time.Unix(m.Timestamp, 0)
			if !sameDay(when, previous) {
				h.rows = append(h.rows, row{i, line{dayLabel(when, now), -1}, true})
				previous = when
			}
			body := plain(m.Text, true)
			if m.Kind == "deleted" {
				body = "Mensaje eliminado"
			} else if m.ReplyTo != "" {
				body = "↳ " + body
			}
			if m.Edited && m.Kind != "deleted" {
				body += "  (editado)"
			}
			for _, l := range wrap(body, width) {
				h.rows = append(h.rows, row{item: i, line: l})
				if m.ID == h.anchorID && l.start <= h.anchorOffset {
					h.scroll = -len(h.rows)
				}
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

func (h *timeline) revealReply(height int) {
	for i, r := range h.rows {
		if r.date || h.items[r.item].ID != h.reply {
			continue
		}
		h.scroll = min(len(h.rows)-i-1, max(h.scroll, len(h.rows)-i-height))
		return
	}
}

func sameDay(a, b time.Time) bool {
	return a.Year() == b.Year() && a.YearDay() == b.YearDay()
}

func dayLabel(t, now time.Time) string {
	switch {
	case sameDay(t, now):
		return "Hoy"
	case sameDay(t, now.AddDate(0, 0, -1)):
		return "Ayer"
	default:
		return t.Format("02/01/2006")
	}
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

func (p *painter) receipt(x, y int, state string) {
	switch state {
	case "read":
		p.put(x, y, 2, "✓✓", p.accent)
	case "delivered":
		p.put(x, y, 2, "✓✓", p.muted)
	case "sent":
		p.put(x+1, y, 1, "✓", p.muted)
	case "pending":
		p.put(x+1, y, 1, "…", p.muted)
	case "failed":
		p.put(x+1, y, 1, "!", p.warning)
	case "unknown":
		p.put(x+1, y, 1, "?", p.warning)
	}
}

func (a *app) drawHistory(now time.Time) {
	p, l, h := a.p, a.layout, &a.history
	x, w := l.mainX+1, l.mainWidth-2
	nameWidth := max(5, min(15, w/7))
	bodyX := x + 7 + nameWidth + 2
	bodyWidth := x + w - bodyX
	h.prepare(bodyWidth, l.bodyRows, now)
	if a.focus == selectReply {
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
	end := len(h.rows) - h.scroll
	start := max(0, end-l.bodyRows)
	y := 2 + max(0, l.bodyRows-end)
	for _, r := range h.rows[start:end] {
		m := h.items[r.item]
		if r.date {
			p.put(x+(w-cells(r.text))/2, y, w, r.text, p.muted)
			y++
			continue
		}
		style := p.text
		if m.Kind == "deleted" {
			style = p.muted.Italic(true)
		}
		if a.focus == selectReply && m.ID == h.reply {
			style = p.active
			p.fill(bodyX, y, bodyWidth, " ", style)
			p.put(x-1, y, 1, "▌", p.accent)
		}
		if r.start == 0 {
			p.put(x, y, 5, time.Unix(m.Timestamp, 0).Format("15:04"), p.muted)
			nameStyle := p.name
			if m.FromMe {
				p.receipt(bodyX-7, y, m.Status)
				nameStyle = p.accent
			}
			author := elide(sender(m, a.selected), nameWidth)
			p.put(bodyX-2-cells(author), y, nameWidth, author, nameStyle)
		}
		p.put(bodyX, y, bodyWidth, r.text, style)
		y++
	}
}

func (a *app) scrollHint(x, y, width int, style tcell.Style) {
	if a.history.scroll == 0 && a.history.current() == "" {
		return
	}
	hint := " ↓ Ctrl+Fin "
	if len(hint)+3 <= width {
		a.p.put(x+width-cells(hint)-1, y, cells(hint), hint, style)
	}
}
