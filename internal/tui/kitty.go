package tui

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"io"
	"math/rand/v2"
)

// Only write locally re-encoded, bounded pixels to the alternate TTY. No
// file names, incoming byte streams, message IDs or captions enter an APC.
// https://sw.kovidgoyal.net/kitty/graphics-protocol/
func encodePreview(src *image.RGBA) []byte {
	var b bytes.Buffer
	enc := png.Encoder{CompressionLevel: png.BestSpeed}
	if enc.Encode(&b, src) != nil {
		return nil
	}
	return b.Bytes()
}

type placement struct {
	src              *preview
	id               uint32
	x, y, cols, rows int
	first, total     int
}

type kittyGraphics struct {
	out        io.Writer
	last, next []placement
}

func (g *kittyGraphics) row(src *preview, x, y, cols, total, line int) {
	if n := len(g.next); n != 0 && g.next[n-1].src == src {
		g.next[n-1].rows++
		return
	}
	g.next = append(g.next, placement{src: src, x: x, y: y, cols: cols, rows: 1, first: line, total: total})
}

// Delete placements AND their pixel data before painting a privacy screen.
// Only touch this instance's images. A terminal sync can discard graphics
// independently of the text, so force a fresh transmission on sync.
func (g *kittyGraphics) removeHidden(sync bool) {
	for _, prev := range g.last {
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
			fmt.Fprintf(g.out, "\x1b_Ga=d,d=I,i=%d,q=2\x1b\\", prev.id)
		}
	}
}

func (g *kittyGraphics) show() {
	for i := range g.next {
		cur := &g.next[i]
		if cur.id == 0 {
			cur.id = rand.Uint32() | 1
			g.transmit(cur)
		} else if i < len(g.last) && *cur == g.last[i] {
			continue
		}
		// Crop the source to the portion visible after scrolling. Replacing
		// the same placement moves it without resending the image.
		h := cur.src.image.Rect.Dy()
		y := cur.first * h / cur.total
		height := max(1, (cur.first+cur.rows)*h/cur.total-y)
		fmt.Fprintf(g.out, "\x1b7\x1b[%d;%dH\x1b_Ga=p,i=%d,p=1,q=2,C=1,c=%d,r=%d,y=%d,h=%d\x1b\\\x1b8",
			cur.y+1, cur.x+1, cur.id, cur.cols, cur.rows, y, height)
	}
	clear(g.last)
	g.last, g.next = g.next, g.last[:0]
}

func (g *kittyGraphics) transmit(p *placement) {
	// Each direct transmission chunk carries at most 4096 base64 bytes.
	// Send each complete escape sequence in a single terminal write.
	buf := make([]byte, 0, 4096+64)
	for data := p.src.png; len(data) > 0; {
		n := min(3072, len(data))
		buf = append(buf[:0], "\x1b_G"...)
		if len(data) == len(p.src.png) {
			buf = fmt.Appendf(buf, "a=t,f=100,i=%d,", p.id)
		}
		if len(data) > n {
			buf = append(buf, "q=2,m=1;"...)
		} else {
			buf = append(buf, "q=2,m=0;"...)
		}
		buf = base64.StdEncoding.AppendEncode(buf, data[:n])
		buf = append(buf, '\x1b', '\\')
		if _, err := g.out.Write(buf); err != nil {
			return
		}
		data = data[n:]
	}
}
