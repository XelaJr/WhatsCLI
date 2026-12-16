package tui

import (
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// The sidebar is grouped, but the selected conversation is always identified
// by its JID. Indices are only used to navigate the current page.
func (a *app) index() int {
	items := a.chats[a.group].items
	if a.selectedIdx >= 0 && a.selectedIdx < len(items) && items[a.selectedIdx].ID == a.selected.ID {
		return a.selectedIdx
	}
	for i, chat := range items {
		if chat.ID == a.selected.ID {
			a.selectedIdx = i
			return i
		}
	}
	a.selectedIdx = -1
	return -1
}

func (a *app) choose(group, index int) {
	items := a.chats[group].items
	if index < 0 || index >= len(items) {
		return
	}
	chat := items[index]
	if chat.ID != a.selected.ID {
		a.cancelImageCopy()
		if a.focus == composer {
			a.clearSelection()
		}
		a.saveHistoryPreviews()
		a.history = timeline{loading: true}
		a.expiryAt = nil
		a.markFailed = ""
		a.want |= messages
	}
	a.group, a.selected, a.selectedIdx = group, chat, index
}

func (a *app) open() {
	if a.selected.ID == "" {
		a.openWhenLoaded = a.searchAt != nil || a.reading || a.want&contacts != 0
		if a.openWhenLoaded {
			a.searchAt = nil
			a.want |= contacts
		}
		return
	}
	a.openWhenLoaded, a.focus = false, composer
}

func (a *app) switchGroup() {
	if len(a.chats[1-a.group].items) > 0 {
		a.choose(1-a.group, 0)
		a.focus = list
	}
}

func (a *app) move(step int) {
	section := &a.chats[a.group]
	i := a.index()
	last := len(section.items) - 1
	if last < 0 {
		a.switchGroup()
		return
	}
	if i < 0 {
		a.choose(a.group, 0)
		return
	}
	if (step > 0 && i < last) || (step < 0 && i > 0) {
		a.choose(a.group, min(last, max(0, i+step)))
		return
	}
	if section.page(step > 0) {
		a.selectLast = step < 0
		section.items, section.top = nil, 0
		a.chatsRev++
		a.saveHistoryPreviews()
		a.selected, a.selectedIdx, a.history = model.Chat{}, -1, timeline{}
		a.want |= contacts
		return
	}
	if step > 0 && a.group == 0 {
		a.choose(1, 0)
	} else if step < 0 && a.group == 1 {
		a.choose(0, len(a.chats[0].items)-1)
	}
}

func (a *app) searchChanged() {
	a.openWhenLoaded, a.selectLast = false, false
	a.saveHistoryPreviews()
	if a.focus == findChat {
		a.chats, a.selected, a.selectedIdx = [2]chatPage{}, model.Chat{}, -1
		a.chatsRev++
		a.group = 0
		a.history = timeline{}
		a.searchFields = all
	} else {
		a.history = timeline{search: a.history.search, loading: true}
		a.searchFields = messages
	}
	a.searchAt = time.After(55 * time.Millisecond)
}

func (a *app) clearSearch() {
	a.searchAt, a.searchFields, a.openWhenLoaded, a.selectLast = nil, 0, false, false
	a.search = editor{}
	a.chats, a.focus = [2]chatPage{}, list
	a.chatsRev++
	a.want |= contacts
}

func (a *app) newest() {
	h := &a.history
	if h.current() != "" || h.search.value != "" {
		a.saveHistoryPreviews()
		*h = timeline{loading: true}
		a.want |= messages
	}
	h.scroll, h.toTop = 0, false
}

func (a *app) scroll(lines int) {
	h := &a.history
	if h.loading || lines == 0 || a.layout.tooSmall {
		return
	}
	end := max(0, len(h.rows)-a.layout.bodyRows)
	if (lines > 0 && h.scroll == end) || (lines < 0 && h.scroll == 0) {
		if h.page(lines > 0) {
			h.selection = textRange{}
			a.saveHistoryPreviews()
			h.loading, h.toTop, h.scroll = true, lines < 0, 0
			h.items, h.rows, h.bodies, h.previews = nil, nil, nil, nil
			h.rev++
			a.want |= messages
		}
		return
	}
	h.scroll = max(0, min(h.scroll+lines, end))
}

func (a *app) reply(direction int) {
	if a.selected.ID == "" {
		return
	}
	h := &a.history
	if a.focus != selectReply {
		direction = -1
		h.reply = ""
	}
	start := len(h.items)
	if h.reply != "" {
		for i, m := range h.items {
			if m.ID == h.reply {
				start = i
				break
			}
		}
	} else if last := len(h.rows) - h.scroll - 1; last >= 0 {
		start = int(h.rows[last].item) + 1
	}
	for i := start + direction; i >= 0 && i < len(h.items); i += direction {
		m := h.items[i]
		if m.Kind != "deleted" && m.ID != "" && (m.ExpiresAt == 0 || m.ExpiresAt > time.Now().Unix()) {
			h.reply, a.focus = m.ID, selectReply
			return
		}
	}
	if h.reply == "" {
		a.notify("No hay mensajes que seleccionar en esta página.")
	}
}

func (a *app) confirmReply() {
	h := &a.history
	for _, m := range h.items {
		if m.ID != h.reply || m.Kind == "deleted" || (m.ExpiresAt != 0 && m.ExpiresAt <= time.Now().Unix()) {
			continue
		}
		d := a.draft()
		d.replyTo = m.ID
		d.replyAt, d.replyExpiry = m.Timestamp, m.ExpiresAt
		d.key, d.issue = "", ""
		a.focus, h.reply = composer, ""
		a.newest()
		return
	}
	h.reply, a.focus = "", composer
	a.notify("Ese mensaje ya no está disponible.")
}
