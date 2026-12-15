package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"image"
	"image/draw"
	"image/png"
	"io"
	"math/rand/v2"
	"os"
	"sync"

	"github.com/gdamore/tcell/v2"
)

// Only locally re-encoded pixels enter an APC. This drops metadata and
// eliminates the need for plaintext files, even for full-size photographs.
// https://sw.kovidgoyal.net/kitty/graphics-protocol/
type terminalImage struct {
	size   image.Point
	data   []byte
	rgb    bool        // packed RGB24 for local photos, PNG otherwise
	pixels *image.RGBA // decoded source for cell, Sixel and iTerm2 renderers
}

type imageBuffer struct {
	ctx context.Context
	bytes.Buffer
}

func (b *imageBuffer) Write(data []byte) (int, error) {
	if err := b.ctx.Err(); err != nil {
		return 0, err
	}
	return b.Buffer.Write(data)
}

func encodeTerminalImage(ctx context.Context, src image.Image) *terminalImage {
	if src == nil || ctx.Err() != nil {
		return nil
	}
	// Convert JPEG and lossy WebP in one pass using draw's fast path.
	// Small images, transparent stickers and remote terminals benefit
	// from compression. Locally, sending large photos as RGB avoids
	// another full-resolution encode and decode.
	switch yuv := src.(type) {
	case *image.YCbCr:
		rgba := image.NewRGBA(yuv.Rect)
		draw.Draw(rgba, yuv.Rect, yuv, yuv.Rect.Min, draw.Src)
		if ctx.Err() != nil {
			return nil
		}
		if len(rgba.Pix) > burstBytes && os.Getenv("SSH_CONNECTION") == "" && os.Getenv("SSH_TTY") == "" {
			// The raster is opaque and tightly packed. Drop alpha in place.
			data := rgba.Pix
			n := 0
			for i := 0; i < len(data); i += 4 {
				data[n], data[n+1], data[n+2] = data[i], data[i+1], data[i+2]
				n += 3
			}
			return &terminalImage{size: yuv.Rect.Size(), data: data[:n], rgb: true}
		}
		src = rgba
	case *image.NYCbCrA:
		// WebP supplies straight alpha. Preserve color at translucent
		// edges without a lossy premultiply/unpremultiply round trip.
		rgba := image.NewRGBA(yuv.Rect)
		draw.Draw(rgba, yuv.Rect, &yuv.YCbCr, yuv.Rect.Min, draw.Src)
		for y := range yuv.Rect.Dy() {
			row := yuv.A[y*yuv.AStride:][:yuv.Rect.Dx()]
			for x, alpha := range row {
				rgba.Pix[y*rgba.Stride+x*4+3] = alpha
			}
		}
		src = &image.NRGBA{Pix: rgba.Pix, Stride: rgba.Stride, Rect: rgba.Rect}
	}
	b := imageBuffer{ctx: ctx}
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if enc.Encode(&b, src) != nil || ctx.Err() != nil {
		return nil
	}
	return &terminalImage{size: src.Bounds().Size(), data: b.Bytes()}
}

type placement struct {
	src              *terminalImage
	id               uint32
	cell             image.Point // measured cell at the time of a raster placement
	x, y, cols, rows int
	first, total     int // visible rows of a thumbnail in the conversation
	crop             image.Rectangle
	inset            image.Point // sub-cell positioning for a 1:1 crop
}

type terminalGraphics struct {
	out        io.Writer
	protocol   imageProtocol
	eraseBG    string
	reported   image.Point
	render     *rasterJob
	workers    sync.WaitGroup
	last, next []placement
	upload     *transmission
	resized    bool
}

func (g *terminalGraphics) cellSize() image.Point {
	if g.reported != (image.Point{}) {
		return g.reported
	}
	if tty, ok := g.out.(interface {
		WindowSize() (tcell.WindowSize, error)
	}); ok {
		if ws, err := tty.WindowSize(); err == nil && ws.Width > 0 && ws.Height > 0 {
			w, h := ws.CellDimensions()
			if w > 0 && h > 0 && w <= 128 && h <= 256 {
				return image.Pt(w, h)
			}
		}
	}
	if g.protocol == sixelProtocol && os.Getenv("WT_SESSION") != "" {
		return image.Pt(10, 20)
	}
	if g.protocol != kittyProtocol {
		return image.Pt(8, 16)
	}
	return image.Point{}
}

func (g *terminalGraphics) row(src *terminalImage, x, y, cols, total, line int) {
	if n := len(g.next); n != 0 && g.next[n-1].src == src {
		g.next[n-1].rows++
		return
	}
	g.next = append(g.next, placement{src: src, x: x, y: y, cols: cols, rows: 1, first: line, total: total})
}

// Delete placements AND their pixel data before painting a privacy screen.
// Only touch this instance's images. A terminal sync can discard graphics
// independently of the text, so force a fresh transmission on sync.
func (g *terminalGraphics) removeHidden(sync bool) {
	if g.protocol != kittyProtocol {
		g.removeRaster(sync || g.resized)
		return
	}
	for _, prev := range g.last {
		if prev.id == 0 {
			continue // waiting for another visible transfer to finish
		}
		keep := false
		if !sync {
			for i := range g.next {
				if g.next[i].src == prev.src {
					g.next[i].id = prev.id
					keep = true
					break
				}
			}
		}
		if !keep {
			// Removing a different row must not interrupt this transfer.
			if g.upload != nil && g.upload.id == prev.id {
				g.upload = nil
			}
			fmt.Fprintf(g.out, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", prev.id)
		}
	}
}

func (g *terminalGraphics) show() {
	if g.protocol != kittyProtocol {
		g.showRaster()
		return
	}
	for i := range g.next {
		cur := &g.next[i]
		if cur.id == 0 {
			// Kitty chunks belonging to separate images cannot interleave.
			// Recheck the visible placements after the current upload.
			if g.upload != nil {
				continue
			}
			cur.id = rand.Uint32() | 1
			tx := &transmission{id: cur.id, terminalImage: cur.src}
			if len(tx.data) > burstBytes {
				g.upload = tx
				continue
			}
			if err := tx.write(g.out, len(tx.data)); err != nil {
				continue
			}
		} else if (g.upload != nil && g.upload.id == cur.id) ||
			(!g.resized && i < len(g.last) && *cur == g.last[i]) {
			continue
		}
		g.place(cur)
	}
	clear(g.last)
	g.last, g.next = g.next, g.last[:0]
	g.resized = false
}

func (g *terminalGraphics) place(cur *placement) {
	crop := cur.crop
	if cur.total > 0 {
		// Scroll by replacing the placement without retransmitting the image.
		h := cur.src.size.Y
		y := cur.first * h / cur.total
		bottom := max(y+1, (cur.first+cur.rows)*h/cur.total)
		crop = image.Rect(0, y, cur.src.size.X, bottom)
	}
	cmd := fmt.Appendf(nil, "\x1b7\x1b[%d;%dH\x1b_Ga=p,i=%d,p=1,q=2,C=1,x=%d,y=%d,w=%d,h=%d",
		cur.y+1, cur.x+1, cur.id, crop.Min.X, crop.Min.Y, crop.Dx(), crop.Dy())
	if cur.cols > 0 && cur.rows > 0 {
		cmd = fmt.Appendf(cmd, ",c=%d,r=%d", cur.cols, cur.rows)
	} else {
		// Omitting c,r bypasses resampling: one source pixel per screen pixel.
		cmd = fmt.Appendf(cmd, ",X=%d,Y=%d", cur.inset.X, cur.inset.Y)
	}
	g.out.Write(append(cmd, "\x1b\\\x1b8"...))
}

// The terminal accepts at most 4096 base64 bytes per chunk. Keep a burst
// short enough for focus events, privacy and cancellation between writes.
const burstBytes = 32 * 3072

type transmission struct {
	*terminalImage
	id     uint32
	offset int
	buf    []byte
}

func (tx *transmission) write(out io.Writer, budget int) error {
	if tx.buf == nil {
		tx.buf = make([]byte, 0, 4096+64)
	}
	end := min(len(tx.data), tx.offset+budget)
	for tx.offset < end {
		buf := append(tx.buf[:0], "\x1b_G"...)
		if tx.offset == 0 {
			if tx.rgb {
				buf = fmt.Appendf(buf, "a=t,f=24,s=%d,v=%d,i=%d,", tx.size.X, tx.size.Y, tx.id)
			} else {
				buf = fmt.Appendf(buf, "a=t,f=100,i=%d,", tx.id)
			}
		}
		next := min(len(tx.data), tx.offset+3072)
		if next < len(tx.data) {
			buf = append(buf, "q=2,m=1;"...)
		} else {
			buf = append(buf, "q=2,m=0;"...)
		}
		buf = base64.StdEncoding.AppendEncode(buf, tx.data[tx.offset:next])
		buf = append(buf, '\x1b', '\\')
		n, err := out.Write(buf)
		if err != nil {
			return err
		}
		if n != len(buf) {
			return io.ErrShortWrite
		}
		tx.offset = next
	}
	return nil
}

func (g *terminalGraphics) advance() error {
	tx := g.upload
	if err := tx.write(g.out, burstBytes); err != nil {
		return err
	}
	if tx.offset == len(tx.data) {
		g.upload = nil
		// The user may have scrolled during the upload. Use the latest
		// crop of this image, which can be anywhere in the visible frame.
		for i := range g.last {
			if g.last[i].id == tx.id {
				g.place(&g.last[i])
				break
			}
		}
	}
	return nil
}
