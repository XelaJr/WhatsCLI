package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"

	"github.com/gdamore/tcell/v2"
	"github.com/mattn/go-sixel"
	"golang.org/x/image/draw"
)

// Sixel and iTerm2 paint into the grid. Unlike Kitty, neither needs a
// persistent image ID. Keep only the screen rectangles we actually used.
const (
	painting      = 1
	paintedRaster = 2
)

type rasterJob struct {
	place  placement
	ctx    context.Context
	cancel context.CancelFunc
	strips chan []byte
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

func (g *terminalGraphics) removeRaster(reset bool) {
	cell := g.cellSize()
	for i := range g.next {
		g.next[i].cell = cell
	}
	var erase []byte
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
		if g.protocol == itermProtocol && konsolePNG() {
			// Konsole clears its placement through the inclusive right
			// column. Restore that extra blank cell's background too.
			r.Max.X++
		}
		// In XTerm, ECH clears the visible area but leaves the backing
		// Sixel graphic intact. Writing real cells also removes its pixels
		// when a window covering the terminal is moved away.
		blank := bytes.Repeat([]byte{' '}, r.Dx())
		for y := r.Min.Y; y < r.Max.Y; y++ {
			erase = fmt.Appendf(erase, "\x1b[%d;%dH", y+1, r.Min.X+1)
			erase = append(erase, blank...)
		}
	}
	if len(erase) > 0 {
		_, _ = g.out.Write(append(erase, "\x1b8"...))
	}
}

func (g *terminalGraphics) showRaster() {
	clear(g.last)
	g.last, g.next = g.next, g.last[:0]
	g.resized = false
	if g.render != nil {
		return
	}
	for i := range g.last {
		cur := &g.last[i]
		if cur.id != 0 {
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		cur.id = painting
		job := &rasterJob{place: *cur, ctx: ctx, cancel: cancel, strips: make(chan []byte)}
		g.render = job
		protocol := g.protocol
		g.workers.Go(func() {
			defer close(job.strips)
			job.encode(protocol)
		})
		return
	}
}

func (g *terminalGraphics) drawStrip(data []byte, ok bool) error {
	job := g.render
	if !ok {
		if job.ctx.Err() == nil {
			for i := range g.last {
				if g.last[i] == job.place {
					g.last[i].id = paintedRaster
				}
			}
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
	src := p.src.pixels
	size := p.cells().Size()
	w, h := size.X*p.cell.X, size.Y*p.cell.Y
	if src == nil || w < 1 || h < 1 || w > 8448 || h > 8704 || w*h > 16<<20 {
		return nil
	}
	dst := image.NewRGBA(image.Rect(0, 0, w, h))
	background := image.NewUniform(color.RGBA{R: backgroundRGB >> 16, G: backgroundRGB >> 8 & 255, B: backgroundRGB & 255, A: 255})
	draw.Draw(dst, dst.Rect, background, image.Point{}, draw.Src)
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
	if rect.Size() == crop.Size() {
		draw.Draw(dst, rect, src, crop.Min, draw.Over)
	} else {
		draw.BiLinear.Scale(dst, rect, src, crop, draw.Over, nil)
	}
	return dst
}

func (job *rasterJob) encode(protocol imageProtocol) {
	p := job.place
	img := p.raster()
	if img == nil || job.ctx.Err() != nil {
		return
	}
	// Each band is a complete, independently cancellable command. Keep
	// PNGs below the inline protocol's limit and the input queue responsive.
	rows := max(1, (96<<10)/(img.Rect.Dx()*p.cell.Y))
	for y := 0; y < img.Rect.Dy(); y += rows * p.cell.Y {
		if job.ctx.Err() != nil {
			return
		}
		end := min(img.Rect.Dy(), y+rows*p.cell.Y)
		band := img.SubImage(image.Rect(0, y, img.Rect.Dx(), end)).(*image.RGBA)
		band.Rect = band.Rect.Sub(band.Rect.Min)
		var out bytes.Buffer
		fmt.Fprintf(&out, "\x1b7\x1b[%d;%dH", p.y+y/p.cell.Y+1, p.x+1)
		switch protocol {
		case sixelProtocol:
			enc := sixel.NewEncoder(&out)
			// The raster already contains the composited background. Leave
			// unused bits in the last six-pixel row transparent so a terminal
			// rounding up to a full cell cannot cover the next message.
			enc.Transparent = true
			enc.Dither = true
			if enc.Encode(band) != nil {
				return
			}
		case itermProtocol:
			// inline=1 is essential: this OSC must never request a file save.
			// Send only the cropped, re-encoded raster, without its metadata.
			fmt.Fprintf(&out, "\x1b]1337;File=inline=1;width=%d;height=%d;preserveAspectRatio=0:",
				band.Rect.Dx()/p.cell.X, band.Rect.Dy()/p.cell.Y)
			b64 := base64.NewEncoder(base64.StdEncoding, &out)
			enc := png.Encoder{CompressionLevel: png.BestSpeed}
			if enc.Encode(b64, band) != nil || b64.Close() != nil {
				return
			}
			out.WriteByte('\a')
		}
		out.WriteString("\x1b8")
		select {
		case job.strips <- out.Bytes():
		case <-job.ctx.Done():
			return
		}
	}
}
