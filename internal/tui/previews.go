package tui

import (
	"context"
	"errors"
	"image"
	"slices"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

const (
	maxLocalPreviewWorkers   = 4
	maxNetworkPreviewWorkers = 4
	maxSessionCachedPreviews = 64
	maxSessionCachedBytes    = 8 << 20
)

type mediaWarmer interface {
	WarmMedia(context.Context)
}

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
	lastUsed      uint64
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

type previewJobKey struct {
	chatID  string
	msgID   string
	size    model.ImageSize
	upgrade bool
}

func thumbnailLimit(kind string, cell image.Point) image.Point {
	cols, rows := inlineBounds(kind, 48, 12)
	return image.Pt(min(768, cols*cell.X), min(480, rows*cell.Y))
}

type previewJob struct {
	key     previewJobKey
	message model.Message
	size    model.ImageSize // destination in the chat or the full-screen viewer
	upgrade bool            // use the attachment to sharpen an existing chat preview
	network bool            // true if this job may perform network I/O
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
	source   model.ImageSource
	active   *previewJob // primary active job (latest/highest priority)
	jobs     map[previewJobKey]*previewJob
	localIn  int
	netIn    int
	busy     bool
	done     chan previewResult
	useClock uint64
	warmed   bool
}

func (l *previewLoader) syncState() {
	l.busy = len(l.jobs) > 0
	if l.active != nil {
		if cur, ok := l.jobs[l.active.key]; !ok || cur != l.active {
			l.active = nil
		}
	}
	if l.active == nil && len(l.jobs) > 0 {
		for _, j := range l.jobs {
			l.active = j
			break
		}
	}
}

func (l *previewLoader) cancelJob(key previewJobKey) {
	if j, ok := l.jobs[key]; ok {
		delete(l.jobs, key)
		if j.network {
			l.netIn--
		} else {
			l.localIn--
		}
		j.cancel()
		l.syncState()
	}
}

func (l *previewLoader) cancel() {
	if len(l.jobs) > 0 {
		for k, j := range l.jobs {
			delete(l.jobs, k)
			j.cancel()
		}
	} else if l.active != nil {
		l.active.cancel()
	}
	l.active = nil
	l.localIn, l.netIn = 0, 0
	l.busy = false
}

// Session-scoped bounded RAM cache for already-decoded previews across chat
// switches and page turns while F2 is enabled. Strictly wiped on privacy
// events, F2 off, logout, or revocation.
type cachedPreview struct {
	entry     *preview
	cell      image.Point
	mono      bool
	kitty     bool
	maxHeight int
	approxB   int
	usedAt    uint64
}

type previewCache struct {
	entries map[mediaKey]*cachedPreview
	bytes   int
	clock   uint64
}

func (c *previewCache) clear() {
	c.entries = nil
	c.bytes = 0
}

func (c *previewCache) put(p *preview, cell image.Point, mono, kitty bool, maxHeight int) {
	if p == nil || p.err != nil || !p.ready() {
		return
	}
	if p.message.ExpiresAt > 0 && p.message.ExpiresAt <= time.Now().Unix() {
		return
	}
	if c.entries == nil {
		c.entries = make(map[mediaKey]*cachedPreview, 16)
	}
	key := mediaKey{p.message.ChatID, p.message.ID}
	approx := len(p.file)
	if p.native != nil {
		approx += len(p.native.data)
		if p.native.pixels != nil {
			approx += len(p.native.pixels.Pix)
		}
	}
	if p.image != nil {
		approx += len(p.image.Pix)
	}
	if old, ok := c.entries[key]; ok {
		c.bytes -= old.approxB
	}
	c.clock++
	c.entries[key] = &cachedPreview{
		entry: p, cell: cell, mono: mono, kitty: kitty, maxHeight: maxHeight,
		approxB: approx, usedAt: c.clock,
	}
	c.bytes += approx
	c.evict(key)
}

func (c *previewCache) evict(keep mediaKey) {
	for len(c.entries) > maxSessionCachedPreviews || c.bytes > maxSessionCachedBytes {
		var oldestKey mediaKey
		var oldest *cachedPreview
		for k, v := range c.entries {
			if k == keep {
				continue
			}
			if oldest == nil || v.usedAt < oldest.usedAt {
				oldestKey, oldest = k, v
			}
		}
		if oldest == nil {
			return
		}
		// Drop retained full file first if that brings us under budget,
		// keeping the lightweight encoded thumbnail cached.
		if len(oldest.entry.file) > 0 && len(c.entries) <= maxSessionCachedPreviews {
			c.bytes -= len(oldest.entry.file)
			oldest.approxB -= len(oldest.entry.file)
			oldest.entry.file = nil
			continue
		}
		c.bytes -= oldest.approxB
		delete(c.entries, oldestKey)
	}
}

func (c *previewCache) get(m model.Message, cell image.Point, mono, kitty bool, maxHeight int, nowUnix int64) *preview {
	if len(c.entries) == 0 {
		return nil
	}
	key := mediaKey{m.ChatID, m.ID}
	cp, ok := c.entries[key]
	if !ok {
		return nil
	}
	if !sameImage(cp.entry.message, m) || (m.ExpiresAt > 0 && m.ExpiresAt <= nowUnix) {
		c.bytes -= cp.approxB
		delete(c.entries, key)
		return nil
	}
	if cp.cell != cell || cp.mono != mono || cp.kitty != kitty || (cell != (image.Point{}) && cp.maxHeight != maxHeight) {
		return nil
	}
	c.clock++
	cp.usedAt = c.clock
	return cp.entry
}

func (a *app) saveHistoryPreviews() {
	if !a.display.ShowMedia || !a.interactive() || a.obscured() {
		return
	}
	h := &a.history
	if len(h.previews) == 0 {
		return
	}
	kitty := a.p.graphics != nil && a.p.graphics.protocol == kittyProtocol
	for _, p := range h.previews {
		if p != nil && p.err == nil && p.ready() {
			a.previewCache.put(p, h.previewCell, h.monochrome, kitty, h.previewHeight)
		}
	}
}

func (a *app) hydrateHistoryPreviews() {
	if !a.display.ShowMedia || !a.interactive() || a.obscured() || len(a.previewCache.entries) == 0 {
		return
	}
	h := &a.history
	nowUnix := time.Now().Unix()
	kitty := a.p.graphics != nil && a.p.graphics.protocol == kittyProtocol
	for _, m := range h.items {
		if m.MediaMissing || (m.Kind != "image" && m.Kind != "sticker") {
			continue
		}
		if h.previews[m.ID] != nil {
			continue
		}
		if cached := a.previewCache.get(m, h.previewCell, h.monochrome, kitty, h.previewHeight, nowUnix); cached != nil {
			if h.previews == nil {
				h.previews = make(map[string]*preview)
			}
			h.previews[m.ID] = cached
		}
	}
}

func (a *app) clearPreviews() {
	a.closeWindow()
	a.recovery.stop()
	a.previews.cancel()
	a.previewCache.clear()
	if a.p.graphics != nil {
		a.p.graphics.purgeNext = true
	}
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
	if len(h.items) == 0 {
		h.previews = nil
		return
	}
	// Check in-place without reallocating a new map on every update.
	for id, p := range h.previews {
		found := false
		for i := range h.items {
			if h.items[i].ID == id {
				found = sameImage(p.message, h.items[i])
				break
			}
		}
		if !found {
			delete(h.previews, id)
			h.pruned = true
		}
	}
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

// Work from the actual viewport after wrapping and scrolling. Local thumbnail
// decodes and network upgrades run in parallel lanes (up to 4 each) so a
// thumbnail-less sticker never blocks instant local thumbnails and multiple
// visible photos sharpen concurrently. Obsolete jobs are cancelled immediately
// without blocking new visible requests.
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
	// Pre-warm WhatsApp's media CDN credentials once F2 is active and online.
	if !l.warmed && a.status.Online && a.status.Synced && !a.status.Demo {
		if warmer, ok := a.api.(mediaWarmer); ok {
			l.warmed = true
			warmer.WarmMedia(a.ctx)
		}
	}
	if h.zoom != "" {
		entry := h.previews[h.zoom]
		if entry == nil || h.detail.full != nil || h.detail.err != nil {
			l.cancel()
			return
		}
		// If F4 follows a visible thumbnail immediately, let its in-flight
		// download finish and reuse the file instead of starting it twice.
		var keepJob *previewJob
		for k, j := range l.jobs {
			if j.requestSize() == model.FullSize && sameImage(j.message, entry.message) {
				keepJob = j
			} else {
				l.cancelJob(k)
			}
		}
		if keepJob != nil {
			l.active = keepJob
			return
		}
		key := previewJobKey{chatID: entry.message.ChatID, msgID: entry.message.ID, size: model.FullSize}
		a.loadImage(&previewJob{
			key: key, message: entry.message, size: model.FullSize,
			network: len(entry.file) == 0,
		}, entry.file)
		return
	}

	// Collect all visible preview messages (newest/bottom first) so we can
	// cancel off-screen jobs and dispatch visible local + network jobs in parallel.
	type visibleItem struct {
		msg     *model.Message
		entry   *preview
		upgrade bool
	}
	var want []visibleItem
	var seenIDs [16]string
	seenN := 0
	var seenMap map[string]struct{}

	end := len(h.rows) - h.scroll
	for i := end - 1; i >= max(0, end-a.layout.bodyRows); i-- {
		r := h.rows[i]
		if r.start != previewRow {
			continue
		}
		m := &h.items[r.item]
		dup := false
		if seenMap != nil {
			_, dup = seenMap[m.ID]
		} else {
			for k := range seenN {
				if seenIDs[k] == m.ID {
					dup = true
					break
				}
			}
		}
		if dup {
			continue
		}
		if seenN < len(seenIDs) {
			seenIDs[seenN] = m.ID
			seenN++
		} else {
			if seenMap == nil {
				seenMap = make(map[string]struct{}, 32)
				for _, id := range seenIDs {
					seenMap[id] = struct{}{}
				}
			}
			seenMap[m.ID] = struct{}{}
		}
		entry := h.previews[m.ID]
		if entry == nil {
			want = append(want, visibleItem{msg: m})
		} else if entry.needsUpgrade(h.previewCell) && (len(entry.file) > 0 || a.status.Synced && a.status.Online) {
			want = append(want, visibleItem{msg: m, entry: entry, upgrade: true})
		}
	}

	// Cancel any active jobs that are no longer visible or no longer needed.
	for k, j := range l.jobs {
		keep := false
		if j.size == model.PreviewSize {
			for _, w := range want {
				if w.upgrade == j.upgrade && sameImage(j.message, *w.msg) {
					keep = true
					break
				}
			}
		}
		if !keep {
			l.cancelJob(k)
		}
	}

	// Dispatch missing initial previews first (up to maxLocalPreviewWorkers).
	// Wait to dispatch lower-priority sharpen upgrades until every visible
	// placeholder has at least its initial preview on screen so large upgrade
	// uploads never stall initial thumbnails.
	hasMissing := false
	for _, w := range want {
		if w.upgrade {
			continue
		}
		hasMissing = true
		key := previewJobKey{chatID: w.msg.ChatID, msgID: w.msg.ID, size: model.PreviewSize}
		if _, running := l.jobs[key]; running {
			continue
		}
		if l.localIn >= maxLocalPreviewWorkers {
			break
		}
		a.loadImage(&previewJob{key: key, message: *w.msg, size: model.PreviewSize}, nil)
	}
	if hasMissing {
		return
	}

	// Dispatch visible upgrades concurrently in the network lane (or local lane
	// if entry.file is already retained in RAM).
	for _, w := range want {
		if !w.upgrade {
			continue
		}
		key := previewJobKey{chatID: w.msg.ChatID, msgID: w.msg.ID, size: model.PreviewSize, upgrade: true}
		if _, running := l.jobs[key]; running {
			continue
		}
		isNet := len(w.entry.file) == 0
		if isNet && l.netIn >= maxNetworkPreviewWorkers {
			break
		}
		if !isNet && l.localIn >= maxLocalPreviewWorkers {
			break
		}
		a.loadImage(&previewJob{
			key: key, message: *w.msg, size: model.PreviewSize,
			upgrade: true, network: isNet,
		}, w.entry.file)
	}
}

func (a *app) loadImage(job *previewJob, file []byte) {
	l := &a.previews
	if l.done == nil {
		l.done = make(chan previewResult, 16)
	}
	if l.jobs == nil {
		l.jobs = make(map[previewJobKey]*previewJob, 8)
	}
	ctx, cancel := context.WithTimeout(a.ctx, 12*time.Second)
	job.cancel = cancel
	cell := a.history.previewCell
	maxW := a.history.width
	maxH := a.history.previewHeight
	mono := a.history.monochrome
	kitty := a.p.graphics != nil && a.p.graphics.protocol == kittyProtocol
	source := l.source
	l.jobs[job.key] = job
	if job.network {
		l.netIn++
	} else {
		l.localIn++
	}
	l.active = job
	l.busy = true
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
			p.decode(ctx, data, job.size, cell, maxW, maxH, mono, kitty)
			// A thumbnail can have the right file signature but still be
			// truncated. Try the attachment once, under the same visibility
			// and timeout limits as a message with no embedded thumbnail.
			if data.Size == model.PreviewSize && data.CanDownload && !p.ready() && ctx.Err() == nil {
				data, p.err = source.LoadImage(ctx, job.message, model.FullSize)
				if p.err == nil {
					p.decode(ctx, data, job.size, cell, maxW, maxH, mono, kitty)
				}
			}
		}
		l.done <- previewResult{job, p}
	})
}

func (p *preview) decode(ctx context.Context, data model.ImageData, size model.ImageSize, cell image.Point, width, height int, mono, kitty bool) {
	if size == model.FullSize {
		p.native = nativeImage(ctx, decodeImage(ctx, data.Bytes), kitty)
	} else if cell == (image.Point{}) {
		p.image = decodePreview(ctx, data.Bytes)
		if p.image != nil && width > 0 && height > 0 {
			// Pre-rasterize text tile off the UI goroutine.
			cols, rows := inlineBounds(p.message.Kind, width, height)
			p.tile.resize(p, cols, rows, mono)
		}
	} else {
		// Keep enough pixels for the largest inline placement at this font size.
		p.limit = thumbnailLimit(p.message.Kind, cell)
		if img, opaque := decodeThumbnailMeta(ctx, data.Bytes, p.limit); img != nil {
			p.native = nativeImageHint(ctx, img, kitty, opaque)
		}
		p.canUpgrade = data.Size == model.PreviewSize && data.CanDownload
	}
	if !p.ready() {
		p.err = model.ErrInvalid
	} else if data.Size == model.FullSize {
		p.file = data.Bytes
	}
}

func (a *app) previewReady(r previewResult) bool {
	l, h := &a.previews, &a.history
	if cur, ok := l.jobs[r.job.key]; ok && cur == r.job {
		delete(l.jobs, r.job.key)
		if r.job.network {
			l.netIn--
		} else {
			l.localIn--
		}
		l.syncState()
	} else {
		// Cancelled or superseded job: discard its result completely.
		return false
	}
	m := r.message
	if !a.display.ShowMedia || !a.active() || !a.interactive() || a.selected.ID != m.ChatID ||
		(m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) {
		return false
	}
	if errors.Is(r.err, model.ErrLocked) || errors.Is(r.err, model.ErrForbidden) || errors.Is(r.err, model.ErrUnlinked) {
		// A media read can observe a revocation before the next snapshot.
		// Apply it now and invalidate any older read still in flight.
		a.generation++
		a.apply(snapshot{generation: a.generation, status: a.status, fields: messages, query: a.messageQuery(), pageErr: r.err})
		return true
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
					h.keepFile(current, r.file, &l.useClock)
				}
			}
			return true
		}
		return false
	}
	if r.job.upgrade {
		entry := h.previews[m.ID]
		if !entry.ready() || !sameImage(entry.message, m) ||
			!slices.ContainsFunc(h.shown, func(area imageArea) bool { return area.id == m.ID }) ||
			(h.zoom != "" && h.zoom != m.ID) {
			return false
		}
		if r.err != nil {
			// A usable thumbnail stays on screen if the download fails.
			entry.upgradeFailed = true
			if h.zoom == m.ID {
				h.detail.err = r.err
			}
			return true
		}
		// Replace only the pixels. Keep the same rows and reading position.
		entry.native, entry.limit, entry.canUpgrade = r.native, r.limit, false
		h.keepFile(entry, r.file, &l.useClock)
		return true
	}
	if h.zoom != "" {
		return false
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
		h.keepFile(&r.preview, r.file, &l.useClock)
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
		return true
	}
	return false
}

// F4 can reuse attachments fetched for visible previews. Bound the total
// retained across the entire page, evicting off-screen LRU entries first so
// currently visible photos remain instant on F4.
func (h *timeline) keepFile(p *preview, file []byte, clock *uint64) {
	if len(file) == 0 {
		return
	}
	*clock++
	p.lastUsed = *clock
	p.file = file
	total := len(file)
	for _, entry := range h.previews {
		if entry != p {
			total += len(entry.file)
		}
	}
	for total > model.MaxImageBytes {
		var victim *preview
		for _, entry := range h.previews {
			if entry == p || len(entry.file) == 0 {
				continue
			}
			if victim == nil || (!entry.visible && victim.visible) ||
				(entry.visible == victim.visible && entry.lastUsed < victim.lastUsed) {
				victim = entry
			}
		}
		if victim == nil {
			break
		}
		total -= len(victim.file)
		victim.file = nil
	}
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
		// Measure only in O(1); rasterize t.cells lazily when visible.
		p.tile.cols, p.tile.rows = p.tile.measure(p, cols, rows)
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
	p.putElided(x, y, width, label, p.mutedItalic)
}
