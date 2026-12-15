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
	native  *terminalImage
	file    []byte // only if obtaining the preview required the actual attachment
	tile    imageTile
	err     error
}

type previewJob struct {
	message model.Message
	size    model.ImageSize
	cancel  context.CancelFunc
}

type previewResult struct {
	job *previewJob
	preview
}

type previewLoader struct {
	source model.ImageSource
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
	h.detail.err = nil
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
	if !a.active() || a.layout.tooSmall || a.layout.mainWidth == 0 || h.loading || l.source == nil {
		l.cancel()
		return
	}
	if h.zoom != "" {
		entry := h.previews[h.zoom]
		if entry == nil || a.p.graphics == nil || h.detail.full != nil || h.detail.err != nil {
			l.cancel()
			return
		}
		if l.active == nil || l.active.size != model.FullSize || !sameImage(l.active.message, entry.message) {
			l.cancel()
			a.loadImage(entry.message, model.FullSize, entry.file)
		}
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
		if l.active != nil && l.active.size == model.PreviewSize && sameImage(l.active.message, *m) {
			return
		}
		if next == nil && h.previews[m.ID] == nil {
			next = m
		}
	}
	l.cancel()
	if next != nil {
		a.loadImage(*next, model.PreviewSize, nil)
	}
}

func (a *app) loadImage(m model.Message, size model.ImageSize, file []byte) {
	l := &a.previews
	if l.busy {
		return
	}
	if l.done == nil {
		l.done = make(chan previewResult, 1)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 12*time.Second)
	job := &previewJob{message: m, size: size, cancel: cancel}
	native := a.p.graphics != nil
	l.busy, l.active = true, job
	a.wg.Go(func() {
		defer cancel()
		p := preview{message: job.message}
		data := model.ImageData{Bytes: file, Size: model.FullSize}
		if len(file) == 0 {
			data, p.err = l.source.LoadImage(ctx, job.message, size)
		}
		if p.err == nil {
			p.decode(ctx, data, size, native)
		}
		l.done <- previewResult{job, p}
	})
}

func (p *preview) decode(ctx context.Context, data model.ImageData, size model.ImageSize, native bool) {
	if size == model.FullSize {
		if data.Size == model.FullSize {
			p.native = encodeTerminalImage(ctx, decodeImage(ctx, data.Bytes))
		}
		if p.native == nil {
			p.err = model.ErrInvalid
		}
		return
	}
	p.image = decodePreview(ctx, data.Bytes)
	if p.image == nil {
		p.err = model.ErrInvalid
	} else if native {
		p.native = encodeTerminalImage(ctx, p.image)
		if data.Size == model.FullSize {
			p.file = data.Bytes
		}
	}
}

func (a *app) previewReady(r previewResult) {
	l, h := &a.previews, &a.history
	l.busy = false
	if l.active != r.job {
		return
	}
	l.active = nil
	m := r.message
	if !a.display.ShowMedia || !a.active() || !a.interactive() || a.selected.ID != m.ChatID ||
		(m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) {
		return
	}
	if errors.Is(r.err, model.ErrLocked) || errors.Is(r.err, model.ErrForbidden) || errors.Is(r.err, model.ErrUnlinked) {
		// A media read can observe a revocation before the next snapshot.
		// Apply it now and invalidate any older read still in flight.
		a.generation++
		a.apply(snapshot{generation: a.generation, status: a.status, fields: messages, query: a.messageQuery(), pageErr: r.err})
		return
	}
	if r.job.size == model.FullSize {
		if current := h.previews[h.zoom]; current != nil && sameImage(current.message, m) {
			h.detail.full, h.detail.err = r.native, r.err
		}
		return
	}
	if h.zoom != "" {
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
		if len(r.file) > 0 {
			// Never retain more than one download budget across the page.
			// This lets F4 reuse a download made for a thumbnail-less sticker.
			left := model.MaxImageBytes - len(r.file)
			for _, entry := range h.previews {
				if len(entry.file) > left {
					entry.file = nil
				}
				left -= len(entry.file)
			}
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
	if p.graphics != nil && entry.native != nil {
		p.graphics.row(entry.native, x, y, t.cols, t.rows, line)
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
