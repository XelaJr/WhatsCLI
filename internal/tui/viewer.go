package tui

import (
	"errors"
	"fmt"
	"image"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

// Only images in the last chat frame can be enlarged. The full-size copy
// belongs solely to the open viewer and never gets added to the page cache.
type imageArea struct {
	id string
	image.Rectangle
}

type imageDetail struct {
	full     *terminalImage
	err      error
	actual   bool
	start    image.Point // top-left source pixel at 100 %
	limit    image.Point
	viewport image.Point
}

func (d *imageDetail) setActual(on bool) {
	if on && d.full != nil && d.limit != (image.Point{}) {
		if !d.actual {
			d.start = d.limit.Div(2)
		}
		d.actual = true
	} else {
		d.actual = false
	}
}

func (d *imageDetail) pan(dx, dy int) {
	d.start.X = min(d.limit.X, max(0, d.start.X+dx*max(1, d.viewport.X/8)))
	d.start.Y = min(d.limit.Y, max(0, d.start.Y+dy*max(1, d.viewport.Y/8)))
}

// Use the measured pixel dimensions instead of assuming every terminal
// font has a 1:2 cell aspect ratio. A photograph that already fits is
// centered at its native size, without stretching it to fill the screen.
func (d *imageDetail) position(src *terminalImage, cell, grid image.Point) placement {
	size := src.size
	pos := placement{src: src, crop: image.Rectangle{Max: size}, x: 1, y: 2}
	if cell.X <= 0 || cell.Y <= 0 {
		d.actual, d.limit = false, image.Point{}
		pos.cols, pos.rows = grid.X, grid.Y
		return pos
	}
	area := image.Pt(grid.X*cell.X, grid.Y*cell.Y)
	d.viewport = image.Pt(min(size.X, area.X), min(size.Y, area.Y))
	d.limit = size.Sub(d.viewport)
	if d.limit == (image.Point{}) {
		d.actual = false
	} else if !d.actual {
		w, h := fitImage(size.X, size.Y, area.X, area.Y)
		pos.cols, pos.rows = (w+cell.X-1)/cell.X, (h+cell.Y-1)/cell.Y
		pos.x += (grid.X - pos.cols) / 2
		pos.y += (grid.Y - pos.rows) / 2
		return pos
	}
	d.pan(0, 0) // clamp after a resize
	pos.crop = image.Rectangle{Min: d.start, Max: d.start.Add(d.viewport)}
	margin := area.Sub(d.viewport).Div(2)
	pos.x += margin.X / cell.X
	pos.y += margin.Y / cell.Y
	pos.inset = image.Pt(margin.X%cell.X, margin.Y%cell.Y)
	return pos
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
		h.detail = imageDetail{}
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
	d := &h.detail
	if p.graphics != nil && (d.full != nil || entry.native != nil) {
		a.drawNativeImage(entry)
	} else {
		t := &h.zoomTile
		t.resize(entry, min(192, w-2), min(72, height-5), p.monochrome)
		x, y := (w-t.cols)/2, 2+(height-5-t.rows)/2
		for row := range t.rows {
			p.imageRow(x, y+row, entry, t, row)
		}
		label := " Vista previa en texto "
		if w >= 56 {
			label = " Vista en texto · Resolución completa en Kitty "
		}
		p.put(2, height-2, w-4, label, p.muted)
	}
	p.center(height-3, elide(plain(entry.message.Text, false), w-2), p.muted)
	pos := p.hintsFrom(1, height-1, "Esc Volver")
	if d.actual {
		pos = p.hintsFrom(pos, height-1, "0 Ajustar", "←↑↓→ Mover")
		if len(items) > 1 {
			pos = p.hintsFrom(pos, height-1, "RePág/AvPág Cambiar")
		}
	} else {
		if d.full != nil && d.limit != (image.Point{}) {
			pos = p.hintsFrom(pos, height-1, "1 Ver al 100 %")
		}
		if len(items) > 1 {
			pos = p.hintsFrom(pos, height-1, "←→ Cambiar")
		}
	}
	p.hintsFrom(pos, height-1, "F2 Ocultar fotos", "^P Ocultar", "F1 Ayuda", "^C Salir")
	return true
}

func (a *app) drawNativeImage(entry *preview) {
	p, d := a.p, &a.history.detail
	g := p.graphics
	pic := d.full
	label, style := "Cargando imagen…", p.muted
	if pic == nil {
		pic = entry.native
		switch {
		case errors.Is(d.err, model.ErrOffline):
			label = "Miniatura · Sin conexión"
		case errors.Is(d.err, model.ErrSyncing):
			label = "Miniatura · Sincronizando…"
		case d.err != nil:
			label = "Solo miniatura · Ctrl+L para reintentar"
		}
	}
	cell := g.cellSize()
	pos := d.position(pic, cell, image.Pt(p.width-2, p.height-5))
	g.next = append(g.next, pos)
	if d.full != nil && g.upload == nil && (len(pic.data) <= burstBytes || len(g.last) > 0 && g.last[0].src == pic) {
		scale := "Ajustada"
		if pos.cols == 0 {
			scale = "100 %"
		}
		label, style = fmt.Sprintf("%d × %d · %s", pic.size.X, pic.size.Y, scale), p.accent
	}
	p.put(2, p.height-2, p.width-4, " "+elide(label, p.width-6)+" ", style)
}
