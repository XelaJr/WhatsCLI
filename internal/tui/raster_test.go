package tui

import (
	"bytes"
	"context"
	"encoding/base64"
	"image"
	"image/color"
	"image/draw"
	"image/png"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/mattn/go-sixel"
)

func testPattern(w, h int) *terminalImage {
	pic := image.NewRGBA(image.Rect(0, 0, w, h))
	draw.Draw(pic, pic.Rect, image.White, image.Point{}, draw.Src)
	draw.Draw(pic, image.Rect(0, 0, w/2, h/2), image.Black, image.Point{}, draw.Src)
	return &terminalImage{size: pic.Rect.Size(), pixels: pic}
}

func decodeBand(t *testing.T, data []byte, protocol imageProtocol) image.Image {
	t.Helper()
	if !bytes.HasPrefix(data, []byte("\x1b7\x1b[")) || !bytes.HasSuffix(data, []byte("\x1b8")) {
		t.Fatal("graphics command changed the cursor")
	}
	if protocol == sixelProtocol {
		i := bytes.Index(data, []byte("\x1bP"))
		if i < 0 || !bytes.HasSuffix(data, []byte("\x1b\\\x1b8")) {
			t.Fatal("invalid Sixel terminator")
		}
		var decoded image.Image
		if err := sixel.NewDecoder(bytes.NewReader(data[i:])).Decode(&decoded); err != nil || decoded == nil {
			t.Fatalf("Sixel cannot be decoded: %v", err)
		}
		return decoded
	}
	header, content, ok := bytes.Cut(data, []byte(":"))
	if !ok || !bytes.Contains(header, []byte("\x1b]1337;File=inline=1;")) ||
		bytes.Contains(header, []byte("name=")) || !bytes.HasSuffix(content, []byte("\a\x1b8")) {
		t.Fatal("expected an inline PNG without a filename")
	}
	decoded, err := png.Decode(base64.NewDecoder(base64.StdEncoding, bytes.NewReader(content[:len(content)-3])))
	if err != nil {
		t.Fatal(err)
	}
	return decoded
}

func TestRasterCommandsMatchSourcePixels(t *testing.T) {
	t.Setenv("KONSOLE_VERSION", "")
	for _, protocol := range []imageProtocol{sixelProtocol, itermProtocol} {
		src := testPattern(600, 400)
		var out bytes.Buffer
		g := terminalGraphics{out: &out, protocol: protocol, reported: image.Pt(10, 20)}
		pos := placement{src: src, crop: image.Rect(80, 40, 520, 360), x: 2, y: 3}
		g.next = []placement{pos}
		g.removeHidden(false)
		g.show()
		if g.render == nil {
			t.Fatal("no raster job")
		}
		defer g.render.cancel()
		y := 0
		for buf := range g.render.strips {
			band := decodeBand(t, buf, protocol)
			if band.Bounds().Dx() != 440 || band.Bounds().Dy()%20 != 0 {
				t.Fatalf("lost cell boundaries in protocol %d: %v", protocol, band.Bounds())
			}
			for by := range band.Bounds().Dy() {
				for _, x := range []int{0, 219, 220, 439} {
					want := src.pixels.RGBAAt(x+80, by+y+40)
					if got := color.RGBAModel.Convert(band.At(x, by)); got != want {
						t.Fatalf("pixel (%d,%d) = %v, want %v", x, by+y, got, want)
					}
				}
			}
			y += band.Bounds().Dy()
			if err := g.drawStrip(buf, true); err != nil {
				t.Fatal(err)
			}
		}
		if err := g.drawStrip(nil, false); err != nil || y != 320 || out.Len() == 0 {
			t.Fatal("incomplete frame")
		}
		out.Reset()
		g.next = append(g.next, pos)
		g.removeHidden(false)
		g.show()
		if g.render != nil || out.Len() != 0 {
			t.Fatal("typing retransmitted an unchanged image")
		}
		g.removeHidden(false)
		g.show()
		if n := bytes.Count(out.Bytes(), bytes.Repeat([]byte{' '}, 44)); n != 16 {
			t.Fatalf("erased %d of 16 rows", n)
		}
	}
}

func TestKonsoleRestoresBackgroundToRightOfPlacement(t *testing.T) {
	t.Setenv("KONSOLE_VERSION", "260803")
	var out bytes.Buffer
	g := terminalGraphics{out: &out, protocol: itermProtocol}
	g.last = []placement{{id: paintedRaster, x: 2, y: 1, cols: 5, rows: 1}}
	g.removeHidden(false)
	if !bytes.Contains(out.Bytes(), []byte("\x1b[2;3H      ")) {
		t.Fatal("stale background remains in the next column")
	}
}

func TestScrollingAndPrivacyInterruptRaster(t *testing.T) {
	src := testPattern(400, 400)
	for _, protocol := range []imageProtocol{sixelProtocol, itermProtocol} {
		var out bytes.Buffer
		g := terminalGraphics{out: &out, protocol: protocol, reported: image.Pt(10, 20)}
		// Scroll the upper (partly black) half off screen.
		for row := 10; row < 20; row++ {
			g.row(src, 1, row-8, 40, 20, row)
		}
		g.removeHidden(false)
		g.show()
		frame := g.last[0].raster()
		if frame.Rect.Size() != image.Pt(400, 200) || frame.RGBAAt(0, 0) != (color.RGBA{255, 255, 255, 255}) {
			t.Fatal("rendered a hidden part of the chat")
		}
		late := take(t, g.render.strips)
		g.removeHidden(false)
		g.show()
		if g.render.ctx.Err() == nil || out.Len() == 0 {
			t.Fatal("did not cancel and erase on hide")
		}
		out.Reset()
		if err := g.drawStrip(late, true); err != nil || out.Len() != 0 {
			t.Fatal("a late strip survived the privacy curtain")
		}
		g.workers.Wait()
	}
}

func TestRetinaReportSharpensAnAlreadyVisibleImage(t *testing.T) {
	a, _, m := tinyPortrait(t)
	g := a.p.graphics
	g.protocol = itermProtocol
	g.reported = image.Pt(8, 16)
	t.Cleanup(func() { a.p.begin(); a.p.show(false); g.workers.Wait() })
	downloads := 0
	a.previews.source = imageSourceFunc(func(_ context.Context, m model.Message, size model.ImageSize) (model.ImageData, error) {
		if size == model.PreviewSize {
			return model.ImageData{Bytes: m.Media.Thumbnail, CanDownload: true}, nil
		}
		downloads++
		return model.ImageData{Bytes: m.Media.Download, Size: model.FullSize}, nil
	})
	a.draw()
	finishPreviews(t, a)
	entry := a.history.previews[m.ID]
	if entry == nil || entry.native == nil || entry.native.size != image.Pt(128, 192) || downloads != 1 {
		t.Fatal("expected the original sized for the first reported cell dimensions")
	}
	g.reported = image.Pt(16, 35)
	a.draw()
	finishPreviews(t, a)
	if entry.native.size != image.Pt(280, 420) || downloads != 1 {
		t.Fatalf("unexpected Retina decode %v after %d downloads", entry.native.size, downloads)
	}
}

func TestGraphicsEraseUsesTheActualTextBackground(t *testing.T) {
	for _, tt := range []struct {
		colors int
		want   string
	}{
		{0, "\x1b[49m"}, {256, "\x1b[48;5;233m"}, {1 << 24, "\x1b[48;2;18;23;30m"},
	} {
		p := palette{colorCount: tt.colors}
		if got := p.eraseBackground(); got != tt.want {
			t.Errorf("%d colors: %q, want %q", tt.colors, got, tt.want)
		}
	}
}
