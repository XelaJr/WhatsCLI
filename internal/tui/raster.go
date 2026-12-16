package tui

import (
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"io"
	"runtime"
	"strconv"
	"sync"

	"github.com/gdamore/tcell/v2"
)

// Sixel and iTerm2 paint into the grid. Unlike Kitty, neither needs a
// persistent image ID. Keep only the screen rectangles we actually used.
const (
	painting      = 1
	paintedRaster = 2

	maxCachedRasters     = 24
	maxCachedRasterBytes = 4 << 20
)

type rasterCacheKey struct {
	src      *terminalImage
	protocol imageProtocol
	cell     image.Point
	cols     int
	rows     int
	first    int
	total    int
	crop     image.Rectangle
	inset    image.Point
}

type rasterBand struct {
	rowOff  int    // cell row offset from placement.y
	payload []byte // protocol payload without cursor save/move/restore
}

type cachedRaster struct {
	bands []rasterBand
	bytes int
}

type rasterJob struct {
	place    placement
	protocol imageProtocol
	ctx      context.Context
	cancel   context.CancelFunc
	strips   chan []byte
	cached   []rasterBand // written before close(strips); read only after channel closes
}

// Match tcell's actual indexed color when blanking raster placements
// so hiding an image does not leave a silhouette of its dimensions.
func (p *palette) eraseBackground() string {
	if p.monochrome || p.colorCount == 0 {
		return "\x1b[49m"
	}
	if p.colorCount >= 1<<24 {
		return fmt.Sprintf("\x1b[48;2;%d;%d;%dm", backgroundRGB>>16, backgroundRGB>>8&255, backgroundRGB&255)
	}
	colors := make([]tcell.Color, min(p.colorCount, 256))
	for i := range colors {
		colors[i] = tcell.PaletteColor(i)
	}
	idx := tcell.FindColor(tcell.NewHexColor(backgroundRGB), colors)
	return fmt.Sprintf("\x1b[48;5;%dm", idx&255)
}

func (p placement) cells() image.Rectangle {
	w, h := p.cols, p.rows
	if w == 0 && h == 0 {
		w = (p.crop.Dx() + p.inset.X + p.cell.X - 1) / p.cell.X
		h = (p.crop.Dy() + p.inset.Y + p.cell.Y - 1) / p.cell.Y
	}
	return image.Rect(p.x, p.y, p.x+w, p.y+h)
}

func (p placement) rasterKey(protocol imageProtocol) rasterCacheKey {
	return rasterCacheKey{
		src:      p.src,
		protocol: protocol,
		cell:     p.cell,
		cols:     p.cols,
		rows:     p.rows,
		first:    p.first,
		total:    p.total,
		crop:     p.crop,
		inset:    p.inset,
	}
}

func (g *terminalGraphics) clearRasterCache() {
	if len(g.rasterCache) == 0 {
		return
	}
	clear(g.rasterCache)
	g.rasterOrder = nil
	g.rasterBytes = 0
	g.cmdBuf = nil
}

func (g *terminalGraphics) getRasterCache(key rasterCacheKey) *cachedRaster {
	if len(g.rasterCache) == 0 {
		return nil
	}
	entry, ok := g.rasterCache[key]
	if !ok {
		return nil
	}
	// Promote to most-recently used.
	for i, k := range g.rasterOrder {
		if k == key {
			if i < len(g.rasterOrder)-1 {
				copy(g.rasterOrder[i:], g.rasterOrder[i+1:])
				g.rasterOrder[len(g.rasterOrder)-1] = key
			}
			break
		}
	}
	return entry
}

func (g *terminalGraphics) putRasterCache(key rasterCacheKey, bands []rasterBand) {
	if len(bands) == 0 {
		return
	}
	size := 0
	for _, b := range bands {
		size += len(b.payload)
	}
	if size == 0 || size > maxCachedRasterBytes/2 {
		return
	}
	if g.rasterCache == nil {
		g.rasterCache = make(map[rasterCacheKey]*cachedRaster, maxCachedRasters)
	}
	if old, ok := g.rasterCache[key]; ok {
		g.rasterBytes -= old.bytes
		old.bands = bands
		old.bytes = size
		g.rasterBytes += size
		_ = g.getRasterCache(key)
		return
	}
	for len(g.rasterOrder) >= maxCachedRasters || (g.rasterBytes+size > maxCachedRasterBytes && len(g.rasterOrder) > 0) {
		evict := g.rasterOrder[0]
		g.rasterOrder = g.rasterOrder[1:]
		if e, ok := g.rasterCache[evict]; ok {
			g.rasterBytes -= e.bytes
			delete(g.rasterCache, evict)
		}
	}
	g.rasterCache[key] = &cachedRaster{bands: bands, bytes: size}
	g.rasterOrder = append(g.rasterOrder, key)
	g.rasterBytes += size
}

func appendPositionedBand(dst []byte, x, y int, payload []byte) []byte {
	dst = append(dst, "\x1b7\x1b["...)
	dst = strconv.AppendInt(dst, int64(y+1), 10)
	dst = append(dst, ';')
	dst = strconv.AppendInt(dst, int64(x+1), 10)
	dst = append(dst, 'H')
	dst = append(dst, payload...)
	return append(dst, "\x1b8"...)
}

var spaceRun = func() [256]byte {
	var b [256]byte
	for i := range b {
		b[i] = ' '
	}
	return b
}()

func appendSpaces(dst []byte, n int) []byte {
	for n >= len(spaceRun) {
		dst = append(dst, spaceRun[:]...)
		n -= len(spaceRun)
	}
	if n > 0 {
		dst = append(dst, spaceRun[:n]...)
	}
	return dst
}

func (g *terminalGraphics) removeRaster(reset bool) {
	keepCache := !reset && g.keepHidden && !g.purgeNext
	g.purgeNext = false
	if !keepCache {
		g.clearRasterCache()
	}
	cell := g.cellSize()
	for i := range g.next {
		g.next[i].cell = cell
	}
	erase := g.cmdBuf[:0]
	konsole := g.protocol == itermProtocol && konsolePNG()
	for _, old := range g.last {
		if old.id == 0 {
			continue
		}
		state := old.id
		old.id = 0
		keep := false
		if !reset {
			for i, cur := range g.next {
				if old == cur {
					g.next[i].id = state
					keep = true
					break
				}
			}
		}
		if keep {
			continue
		}
		if state == painting && g.render != nil {
			g.render.cancel()
		}
		// A blank frame cell in tcell can still carry physical pixels.
		// Erase them before repainting text or showing a privacy curtain.
		if len(erase) == 0 {
			erase = append(erase, "\x1b7\x1b[0m"...)
			erase = append(erase, g.eraseBG...)
		}
		r := old.cells()
		if konsole {
			// Konsole clears its placement through the inclusive right
			// column. Restore that extra blank cell's background too.
			r.Max.X++
		}
		// In XTerm, ECH clears the visible area but leaves the backing
		// Sixel graphic intact. Writing real cells also removes its pixels
		// when a window covering the terminal is moved away.
		cols := r.Dx()
		for y := r.Min.Y; y < r.Max.Y; y++ {
			erase = append(erase, "\x1b["...)
			erase = strconv.AppendInt(erase, int64(y+1), 10)
			erase = append(erase, ';')
			erase = strconv.AppendInt(erase, int64(r.Min.X+1), 10)
			erase = append(erase, 'H')
			erase = appendSpaces(erase, cols)
		}
	}
	if len(erase) > 0 {
		erase = append(erase, "\x1b8"...)
		_, _ = g.out.Write(erase)
	}
	g.cmdBuf = erase[:0]
}

func (g *terminalGraphics) showRaster() {
	clear(g.last)
	g.last, g.next = g.next, g.last[:0]
	g.resized = false
	for i := range g.last {
		cur := &g.last[i]
		if cur.id != 0 {
			continue
		}
		// Instant scroll / F4 return path: reuse position-independent bands
		// cached for this inline placement without rescaling or re-encoding.
		if g.keepHidden && !cur.ephemeral {
			if cached := g.getRasterCache(cur.rasterKey(g.protocol)); cached != nil {
				out := g.cmdBuf[:0]
				for _, band := range cached.bands {
					out = appendPositionedBand(out, cur.x, cur.y+band.rowOff, band.payload)
				}
				_, _ = g.out.Write(out)
				g.cmdBuf = out[:0]
				cur.id = paintedRaster
				continue
			}
		}
		if g.render != nil {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		cur.id = painting
		job := &rasterJob{
			place:    *cur,
			protocol: g.protocol,
			ctx:      ctx,
			cancel:   cancel,
			strips:   make(chan []byte, 4),
		}
		g.render = job
		protocol := g.protocol
		g.workers.Go(func() {
			defer close(job.strips)
			job.encode(protocol)
		})
	}
}

func (g *terminalGraphics) drawStrip(data []byte, ok bool) error {
	job := g.render
	if !ok {
		matched := false
		if job.ctx.Err() == nil {
			for i := range g.last {
				if g.last[i] == job.place {
					g.last[i].id = paintedRaster
					matched = true
				}
			}
		}
		if matched && g.keepHidden && !g.purgeNext && !job.place.ephemeral && len(job.cached) > 0 {
			g.putRasterCache(job.place.rasterKey(job.protocol), job.cached)
		}
		job.cancel()
		g.render = nil
		return nil
	}
	// The message may have been hidden, revoked, scrolled or replaced
	// while this strip was being encoded. No stale pixels reach the tty.
	if job.ctx.Err() != nil {
		return nil
	}
	n, err := g.out.Write(data)
	if err == nil && n != len(data) {
		err = io.ErrShortWrite
	}
	return err
}

func (p placement) raster() *image.RGBA {
	return p.rasterCtx(context.Background())
}

func (p placement) rasterCtx(ctx context.Context) *image.RGBA {
	src := p.src.pixels
	size := p.cells().Size()
	w, h := size.X*p.cell.X, size.Y*p.cell.Y
	if src == nil || w < 1 || h < 1 || w > 8448 || h > 8704 || w*h > 16<<20 || ctx.Err() != nil {
		return nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	crop := p.crop
	rect := dst.Rect
	switch {
	case p.total > 0:
		// Only include the visible portion of a partially scrolled tile.
		y := p.first * src.Rect.Dy() / p.total
		bottom := max(y+1, (p.first+p.rows)*src.Rect.Dy()/p.total)
		crop = image.Rect(0, y, src.Rect.Dx(), bottom)
	case p.cols == 0:
		// Do not resample 1:1 crops, including partial edge cells.
		rect = image.Rectangle{Min: p.inset, Max: p.inset.Add(crop.Size())}
	default:
		iw, ih := fitImage(crop.Dx(), crop.Dy(), w, h)
		offset := image.Pt((w-iw)/2, (h-ih)/2)
		rect = image.Rect(0, 0, iw, ih).Add(offset)
	}
	if !scaleOverBackground(ctx, dst, rect, src, crop, backgroundRGB>>16, backgroundRGB>>8&255, backgroundRGB&255) {
		return nil
	}
	return dst
}

func encodeItermBand(ctx context.Context, band *image.RGBA, cell image.Point) []byte {
	pngData := fastEncodePNGRGBAOpaque(ctx, band)
	if pngData == nil {
		return nil
	}
	// inline=1 is essential: this OSC must never request a file save.
	// Send only the cropped, re-encoded raster, without its metadata.
	b64Len := base64.StdEncoding.EncodedLen(len(pngData))
	out := make([]byte, 0, 80+b64Len)
	out = append(out, "\x1b]1337;File=inline=1;width="...)
	out = strconv.AppendInt(out, int64(band.Rect.Dx()/cell.X), 10)
	out = append(out, ";height="...)
	out = strconv.AppendInt(out, int64(band.Rect.Dy()/cell.Y), 10)
	out = append(out, ";preserveAspectRatio=0:"...)
	out = base64.StdEncoding.AppendEncode(out, pngData)
	out = append(out, '\a')
	return out
}

func (job *rasterJob) encode(protocol imageProtocol) {
	p := job.place
	img := p.rasterCtx(job.ctx)
	if img == nil || job.ctx.Err() != nil {
		return
	}
	var pal *sixelPalette
	if protocol == sixelProtocol {
		pal = buildSixelPalette(job.ctx, img)
		if pal == nil || job.ctx.Err() != nil {
			return
		}
	}
	// Each band is a complete, independently cancellable command. Keep
	// PNGs below the inline protocol's limit and the input queue responsive.
	bandH := max(1, (96<<10)/(img.Rect.Dx()*p.cell.Y)) * p.cell.Y
	totalH := img.Rect.Dy()
	nBands := (totalH + bandH - 1) / bandH
	cacheable := !p.ephemeral
	var cached []rasterBand
	if cacheable {
		cached = make([]rasterBand, nBands)
	}

	encodeOne := func(idx int) (rowOff int, payload []byte) {
		y := idx * bandH
		end := min(totalH, y+bandH)
		band := img.SubImage(image.Rect(0, y, img.Rect.Dx(), end)).(*image.RGBA)
		band.Rect = band.Rect.Sub(band.Rect.Min)
		rowOff = y / p.cell.Y
		switch protocol {
		case sixelProtocol:
			payload = encodeSixelBand(job.ctx, band, pal)
		case itermProtocol:
			payload = encodeItermBand(job.ctx, band, p.cell)
		}
		return rowOff, payload
	}

	workers := min(nBands, min(4, runtime.GOMAXPROCS(0)))
	if workers <= 1 {
		for idx := range nBands {
			if job.ctx.Err() != nil {
				return
			}
			rowOff, payload := encodeOne(idx)
			if payload == nil || job.ctx.Err() != nil {
				return
			}
			if cacheable {
				cached[idx] = rasterBand{rowOff: rowOff, payload: payload}
			}
			wire := appendPositionedBand(make([]byte, 0, len(payload)+24), p.x, p.y+rowOff, payload)
			select {
			case job.strips <- wire:
			case <-job.ctx.Done():
				return
			}
		}
		if cacheable && job.ctx.Err() == nil {
			job.cached = cached
		}
		return
	}

	// Parallel pipelined band encoding: encode multiple bands concurrently
	// while streaming each band to the TTY in exact top-to-bottom order the
	// instant it completes.
	type bandResult struct {
		rowOff  int
		payload []byte
	}
	slots := make([]chan bandResult, nBands)
	for i := range slots {
		slots[i] = make(chan bandResult, 1)
	}
	tasks := make(chan int, nBands)
	for i := range nBands {
		tasks <- i
	}
	close(tasks)

	var wg sync.WaitGroup
	for range workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for idx := range tasks {
				if job.ctx.Err() != nil {
					slots[idx] <- bandResult{}
					continue
				}
				rowOff, payload := encodeOne(idx)
				slots[idx] <- bandResult{rowOff: rowOff, payload: payload}
			}
		}()
	}
	defer wg.Wait()

	for idx := range nBands {
		var res bandResult
		select {
		case res = <-slots[idx]:
		case <-job.ctx.Done():
			return
		}
		if res.payload == nil || job.ctx.Err() != nil {
			return
		}
		if cacheable {
			cached[idx] = rasterBand{rowOff: res.rowOff, payload: res.payload}
		}
		wire := appendPositionedBand(make([]byte, 0, len(res.payload)+24), p.x, p.y+res.rowOff, res.payload)
		select {
		case job.strips <- wire:
		case <-job.ctx.Done():
			return
		}
	}
	if cacheable && job.ctx.Err() == nil {
		job.cached = cached
	}
}
