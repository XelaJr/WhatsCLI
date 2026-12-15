package tui

import (
	"context"
	"errors"
	"image"
	"slices"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

type preview struct {
	message model.Message
	image   *image.RGBA
	png     []byte
	tile    imageTile
	err     error
}

type previewJob struct {
	message model.Message
	cancel  context.CancelFunc
}

type previewResult struct {
	job *previewJob
	preview
}

type previewLoader struct {
	source model.Previewer
	active *previewJob
	busy   bool
	done   chan previewResult
}

func (l *previewLoader) cancel() {
	if l.active != nil {
		l.active.cancel()
		l.active = nil
	}
}

func (a *app) clearPreviews() {
	a.previews.cancel()
	h := &a.history
	if h.previews != nil {
		h.invalidate()
		h.previews, h.shown = nil, nil
		h.zoomTo("")
	}
}

// Keep at most one page of reduced images. A receipt change does not
// invalidate a preview. An edit, a different sender or a new timer does.
func sameImage(a, b model.Message) bool {
	return a.ChatID == b.ChatID && a.ID == b.ID && a.SenderID == b.SenderID &&
		a.FromMe == b.FromMe && a.Kind == b.Kind && a.Timestamp == b.Timestamp &&
		a.ExpiresAt == b.ExpiresAt && a.Edited == b.Edited && a.Text == b.Text
}

func (h *timeline) prunePreviews() {
	if len(h.previews) == 0 {
		return
	}
	keep := make(map[string]*preview, len(h.previews))
	for _, m := range h.items {
		if p := h.previews[m.ID]; p != nil && sameImage(p.message, m) {
			keep[m.ID] = p
		}
	}
	h.previews = keep
}

func (h *timeline) retryPreviews() {
	for id, p := range h.previews {
		if p.err != nil {
			delete(h.previews, id)
		}
	}
}

// Work from the actual viewport after wrapping and scrolling. Keep only
// one decoder running, even if a cancelled job is still unwinding. There is
// no queue of speculative requests for the rest of the history.
func (a *app) loadVisiblePreview() {
	l, h := &a.previews, &a.history
	if !a.display.ShowMedia {
		return
	}
	if !a.interactive() || a.hidden || a.blurred && a.maskOnBlur() {
		a.clearPreviews()
		return
	}
	if !a.chatActive() || a.layout.tooSmall || a.layout.mainWidth == 0 || h.loading || l.source == nil {
		l.cancel()
		return
	}
	var next *model.Message
	end := len(h.rows) - h.scroll
	for i := end - 1; i >= max(0, end-a.layout.bodyRows); i-- {
		r := h.rows[i]
		if r.start != previewRow {
			continue
		}
		m := &h.items[r.item]
		if l.active != nil && sameImage(l.active.message, *m) {
			return
		}
		if next == nil && h.previews[m.ID] == nil {
			next = m
		}
	}
	l.cancel()
	if next == nil || l.busy {
		return
	}
	if l.done == nil {
		l.done = make(chan previewResult, 1)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 12*time.Second)
	job := &previewJob{message: *next, cancel: cancel}
	native := a.p.graphics != nil
	l.busy, l.active = true, job
	a.wg.Go(func() {
		defer cancel()
		p := preview{message: job.message}
		data, err := l.source.Preview(ctx, job.message)
		p.err = err
		if err == nil {
			p.image = decodePreview(ctx, data)
			if p.image == nil {
				p.err = model.ErrInvalid
			} else if native && ctx.Err() == nil {
				p.png = encodePreview(p.image)
			}
		}
		l.done <- previewResult{job, p}
	})
}

func (a *app) previewReady(r previewResult) {
	l, h := &a.previews, &a.history
	l.busy = false
	if l.active != r.job {
		return
	}
	l.active = nil
	m := r.message
	if !a.display.ShowMedia || !a.chatActive() || !a.interactive() || a.selected.ID != m.ChatID ||
		(m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) {
		return
	}
	// Recheck the placeholder in the current viewport. Replacing just that
	// row avoids wrapping and sanitizing the whole history on each arrival.
	end := len(h.rows) - h.scroll
	for i := end - 1; i >= max(0, end-a.layout.bodyRows); i-- {
		line := h.rows[i]
		if line.start != previewRow || !sameImage(m, h.items[line.item]) {
			continue
		}
		if h.previews == nil {
			h.previews = make(map[string]*preview)
		}
		h.previews[m.ID] = &r.preview
		n := r.inlineRows(h.width, h.previewHeight, h.monochrome) - 1
		if n > 0 {
			size := len(h.rows)
			h.rows = slices.Grow(h.rows, n)[:size+n]
			copy(h.rows[i+1+n:], h.rows[i+1:size])
			for j := 1; j <= n; j++ {
				h.rows[i+j] = row{item: line.item, start: previewRow, end: int32(j)}
			}
			if h.scroll > 0 && i == end-1 {
				h.scroll += n // keep the first image line under the reader
			}
		}
		return
	}
}

func (p *preview) inlineRows(width, height int, mono bool) int {
	if p == nil || p.image == nil {
		return 1
	}
	cols, rows := min(48, width), height
	if p.message.Kind == "sticker" {
		cols, rows = min(cols, 16), max(2, rows*2/3)
	}
	p.tile.resize(p, cols, rows, mono)
	return p.tile.rows
}

func (h *timeline) appendPreview(i, width int, anchored bool) {
	n := h.previews[h.items[i].ID].inlineRows(width, h.previewHeight, h.monochrome)
	for y := range n {
		h.rows = append(h.rows, row{item: int32(i), start: previewRow, end: int32(y)})
		if anchored && int32(y) < h.anchorPreview {
			h.scroll = -len(h.rows)
		}
	}
}

func (p *painter) imageRow(x, y int, entry *preview, t *imageTile, line int) {
	if p.graphics != nil && len(entry.png) != 0 {
		p.graphics.row(entry, x, y, t.cols, t.rows, line)
		return
	}
	offset := y*p.width + x
	copy(p.frame[offset:offset+t.cols], t.cells[line*t.cols:(line+1)*t.cols])
}

func (p *painter) previewLabel(x, y, width int, entry *preview) {
	label := "Cargando…"
	if entry != nil {
		switch {
		case errors.Is(entry.err, model.ErrOffline):
			label = "Sin conexión"
		case errors.Is(entry.err, model.ErrSyncing):
			label = "Sincronizando…"
		default:
			label = "Vista no disponible"
		}
	}
	p.put(x, y, width, elide(label, width), p.mutedItalic)
}
