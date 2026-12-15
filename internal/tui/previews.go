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
	message       model.Message
	image         *image.RGBA // text terminals
	native        *terminalImage
	file          []byte      // attachment already downloaded for a preview, reusable by F4
	limit         image.Point // resolution budget used for this inline decode
	tile          imageTile
	err           error
	visible       bool
	canUpgrade    bool
	upgradeFailed bool
}

func (p *preview) ready() bool {
	return p != nil && (p.image != nil || p.native != nil)
}

func (p *preview) needsUpgrade(cell image.Point) bool {
	if p.upgradeFailed || p.native == nil {
		return false
	}
	if !p.canUpgrade {
		// A terminal may report its Retina scale after the first frame,
		// or the user may increase the font size. Reuse an existing file
		// for a larger decode, without downloading it again on resize.
		limit := thumbnailLimit(p.message.Kind, cell)
		return len(p.file) > 0 && (limit.X > p.limit.X || limit.Y > p.limit.Y) &&
			(p.native.size.X < p.tile.cols*cell.X || p.native.size.Y < p.tile.rows*cell.Y)
	}
	// Fetch an attachment only if the thumbnail provides less than 75%
	// of the pixels needed along either axis of the visible tile.
	return p.native.size.X*4 < p.tile.cols*cell.X*3 || p.native.size.Y*4 < p.tile.rows*cell.Y*3
}

func thumbnailLimit(kind string, cell image.Point) image.Point {
	cols, rows := inlineBounds(kind, 48, 12)
	return image.Pt(min(768, cols*cell.X), min(480, rows*cell.Y))
}

type previewJob struct {
	message model.Message
	size    model.ImageSize // destination in the chat or the full-screen viewer
	upgrade bool            // use the attachment to sharpen an existing chat preview
	cancel  context.CancelFunc
}

func (j *previewJob) requestSize() model.ImageSize {
	if j.upgrade {
		return model.FullSize
	}
	return j.size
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
	a.closeWindow()
	a.recovery.stop()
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
	return a.SameAttachment(b) && a.Text == b.Text && a.MediaMissing == b.MediaMissing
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
		p.upgradeFailed = false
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
	if a.window != nil || h.detail.waitFocus && a.blurred && !a.hidden && a.interactive() {
		l.cancel()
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
		if entry == nil || h.detail.full != nil || h.detail.err != nil {
			l.cancel()
			return
		}
		// If F4 follows a visible thumbnail immediately, let its in-flight
		// download finish and reuse the file instead of starting it twice.
		if l.active == nil || l.active.requestSize() != model.FullSize || !sameImage(l.active.message, entry.message) {
			l.cancel()
			a.loadImage(&previewJob{message: entry.message, size: model.FullSize}, entry.file)
		}
		return
	}
	var next, upgrade *model.Message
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
		entry := h.previews[m.ID]
		if next == nil && entry == nil {
			next = m
		} else if upgrade == nil && entry != nil && entry.needsUpgrade(h.previewCell) &&
			(len(entry.file) > 0 || a.status.Synced && a.status.Online) {
			upgrade = m
		}
	}
	l.cancel()
	if next != nil {
		a.loadImage(&previewJob{message: *next, size: model.PreviewSize}, nil)
	} else if upgrade != nil {
		a.loadImage(&previewJob{message: *upgrade, size: model.PreviewSize, upgrade: true}, h.previews[upgrade.ID].file)
	}
}

func (a *app) loadImage(job *previewJob, file []byte) {
	l := &a.previews
	if l.busy {
		return
	}
	if l.done == nil {
		l.done = make(chan previewResult, 1)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 12*time.Second)
	job.cancel = cancel
	cell := a.history.previewCell
	kitty := a.p.graphics != nil && a.p.graphics.protocol == kittyProtocol
	source := l.source
	l.busy, l.active = true, job
	a.wg.Go(func() {
		defer cancel()
		p := preview{message: job.message}
		data := model.ImageData{Bytes: file, Size: model.FullSize}
		if len(file) == 0 {
			request := job.requestSize()
			data, p.err = source.LoadImage(ctx, job.message, request)
			if p.err == nil && request == model.FullSize && data.Size != model.FullSize {
				p.err = model.ErrInvalid
			}
		}
		if p.err == nil {
			p.decode(ctx, data, job.size, cell, kitty)
			// A thumbnail can have the right file signature but still be
			// truncated. Try the attachment once, under the same visibility
			// and timeout limits as a message with no embedded thumbnail.
			if data.Size == model.PreviewSize && data.CanDownload && !p.ready() && ctx.Err() == nil {
				data, p.err = source.LoadImage(ctx, job.message, model.FullSize)
				if p.err == nil {
					p.decode(ctx, data, job.size, cell, kitty)
				}
			}
		}
		l.done <- previewResult{job, p}
	})
}

func (p *preview) decode(ctx context.Context, data model.ImageData, size model.ImageSize, cell image.Point, kitty bool) {
	if size == model.FullSize {
		p.native = nativeImage(ctx, decodeImage(ctx, data.Bytes), kitty)
	} else if cell == (image.Point{}) {
		p.image = decodePreview(ctx, data.Bytes)
	} else {
		// Keep enough pixels for the largest inline placement at this font size.
		p.limit = thumbnailLimit(p.message.Kind, cell)
		if img := decodeThumbnail(ctx, data.Bytes, p.limit); img != nil {
			p.native = nativeImage(ctx, img, kitty)
		}
		p.canUpgrade = data.Size == model.PreviewSize && data.CanDownload
	}
	if !p.ready() {
		p.err = model.ErrInvalid
	} else if data.Size == model.FullSize {
		p.file = data.Bytes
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
			h.zoomTile = imageTile{}
			// F4 may have won the race with a pending inline improvement.
			// Reuse its download when returning to the chat.
			if r.err == nil {
				current.upgradeFailed = false
				if current.needsUpgrade(h.previewCell) {
					h.keepFile(current, r.file)
				}
			}
		}
		return
	}
	if r.job.upgrade {
		entry := h.previews[m.ID]
		if !entry.ready() || !sameImage(entry.message, m) ||
			!slices.ContainsFunc(h.shown, func(area imageArea) bool { return area.id == m.ID }) ||
			(h.zoom != "" && h.zoom != m.ID) {
			return
		}
		if r.err != nil {
			// A usable thumbnail stays on screen if the download fails.
			entry.upgradeFailed = true
			if h.zoom == m.ID {
				h.detail.err = r.err
			}
			return
		}
		// Replace only the pixels. Keep the same rows and reading position.
		entry.native, entry.limit, entry.canUpgrade = r.native, r.limit, false
		h.keepFile(entry, r.file)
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
		h.keepFile(&r.preview, r.file)
		h.previews[m.ID] = &r.preview
		n := r.inlineRows(h.width, h.previewHeight, h.monochrome, h.previewCell) - 1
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

// F4 can reuse attachments fetched for visible previews. Bound the total
// retained across the entire page, including photos that left the viewport.
func (h *timeline) keepFile(p *preview, file []byte) {
	if len(file) == 0 {
		return
	}
	left := model.MaxImageBytes - len(file)
	for _, entry := range h.previews {
		if entry == p {
			continue
		}
		if len(entry.file) > left {
			entry.file = nil
		}
		left -= len(entry.file)
	}
	p.file = file
}

func inlineBounds(kind string, width, height int) (int, int) {
	if kind == "sticker" {
		return min(width, 16), max(2, height*2/3)
	}
	return min(width, 48), height
}

func (p *preview) inlineRows(width, height int, mono bool, cell image.Point) int {
	if !p.ready() {
		return 1
	}
	cols, rows := inlineBounds(p.message.Kind, width, height)
	if p.native != nil {
		src := p.native.size
		w, h := fitImage(src.X, src.Y, cols*cell.X, rows*cell.Y)
		p.tile.cols = max(1, (w+cell.X/2)/cell.X)
		p.tile.rows = max(1, (h+cell.Y/2)/cell.Y)
	} else {
		p.tile.resize(p, cols, rows, mono)
	}
	return p.tile.rows
}

func (h *timeline) appendPreview(i, width int, anchored bool) {
	n := h.previews[h.items[i].ID].inlineRows(width, h.previewHeight, h.monochrome, h.previewCell)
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
		case errors.Is(entry.err, model.ErrNotFound), errors.Is(entry.err, context.DeadlineExceeded):
			label = "No se pudo descargar"
		case errors.Is(entry.err, model.ErrInvalid):
			label = "Imagen no compatible"
		default:
			label = "Vista no disponible"
		}
	}
	p.put(x, y, width, elide(label, width), p.mutedItalic)
}
