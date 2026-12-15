package tui

import (
	"fmt"
	"image"
	"time"
)

// Only images in the last chat frame can be enlarged. This keeps navigation
// local to what the user saw and never requests another download.
type imageArea struct {
	id string
	image.Rectangle
}

func (h *timeline) addArea(id string, x, y, cols int) {
	if n := len(h.shown); n > 0 && h.shown[n-1].id == id {
		h.shown[n-1].Max.Y = y + 1
		return
	}
	h.shown = append(h.shown, imageArea{id, image.Rect(x, y, x+cols, y+1)})
}

func (h *timeline) zoomTo(id string) {
	if h.zoom != id {
		h.zoom, h.zoomTile = id, imageTile{}
	}
}

func (h *timeline) enlarge() {
	// Prefer a selected reply, then the latest photo, then the latest sticker.
	var last string
	for i := len(h.shown) - 1; i >= 0; i-- {
		id := h.shown[i].id
		p := h.previews[id]
		if p == nil || p.image == nil {
			continue
		}
		if id == h.reply {
			h.zoomTo(id)
			return
		}
		if last == "" || h.previews[last].message.Kind == "sticker" && p.message.Kind == "image" {
			last = id
		}
	}
	h.zoomTo(last)
}

func (h *timeline) stepImage(step int) {
	for i, area := range h.shown {
		if area.id == h.zoom {
			h.zoomTo(h.shown[(i+step+len(h.shown))%len(h.shown)].id)
			return
		}
	}
}

func (a *app) drawZoom(now time.Time) bool {
	h, p := &a.history, a.p
	if h.zoom == "" {
		return false
	}
	// The message list can change or an image can expire while enlarged.
	items := h.shown[:0]
	index := 0
	for _, area := range h.shown {
		e := h.previews[area.id]
		if e == nil || e.image == nil || (e.message.ExpiresAt != 0 && e.message.ExpiresAt <= now.Unix()) {
			delete(h.previews, area.id)
			continue
		}
		items = append(items, area)
		if area.id == h.zoom {
			index = len(items)
		}
	}
	h.shown = items
	if index == 0 {
		h.zoomTo("")
		return false
	}
	entry := h.previews[h.zoom]
	w, height := p.width, p.height
	a.layout.mainWidth = w
	a.drawHeader()
	p.rule(0, 1, w)
	p.rule(0, height-2, w)
	if len(items) > 1 {
		label := fmt.Sprintf(" %d / %d ", index, len(items))
		p.put(w-len(label)-2, 1, len(label), label, p.name)
	}
	if a.display.KeepVisible {
		p.put(2, 1, 18, " Visible sin foco ", p.warning)
	}
	t := &h.zoomTile
	t.resize(entry, min(192, w-2), min(72, height-5), p.monochrome)
	x, y := (w-t.cols)/2, 2+(height-5-t.rows)/2
	for row := range t.rows {
		p.imageRow(x, y+row, entry, t, row)
	}
	p.center(height-3, elide(plain(entry.message.Text, false), w-2), p.muted)
	pos := p.hintsFrom(1, height-1, "Esc Volver")
	if len(items) > 1 {
		pos = p.hintsFrom(pos, height-1, "←→ Cambiar")
	}
	p.hintsFrom(pos, height-1, "F2 Ocultar fotos", "^P Ocultar", "F1 Ayuda", "^C Salir")
	return true
}
