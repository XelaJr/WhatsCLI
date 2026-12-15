package tui

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	_ "image/jpeg"
	_ "image/png"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

// Check dimensions before allocating the raster. The same limits apply
// to embedded previews and the attachment opened in the viewer.
func decodeImage(ctx context.Context, data []byte) image.Image {
	if len(data) == 0 || len(data) > model.MaxImageBytes || ctx.Err() != nil {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 ||
		cfg.Width*cfg.Height > 12<<20 {
		return nil
	}
	var src image.Image
	switch format {
	case "jpeg", "png", "webp":
		if format == "webp" && len(data) >= 30 && string(data[12:16]) == "VP8X" && data[20]&2 != 0 {
			src = firstStickerFrame(data, cfg)
		} else {
			src, _, err = image.Decode(bytes.NewReader(data))
		}
	default:
		return nil
	}
	if err != nil || src == nil || ctx.Err() != nil || src.Bounds().Size() != image.Pt(cfg.Width, cfg.Height) {
		return nil
	}
	return src
}

func nativeImage(ctx context.Context, src image.Image, kitty bool) *terminalImage {
	if src == nil || ctx.Err() != nil {
		return nil
	}
	if kitty {
		return encodeTerminalImage(ctx, src)
	}
	rgba, ok := src.(*image.RGBA)
	if !ok {
		rgba = image.NewRGBA(src.Bounds())
		draw.Draw(rgba, rgba.Rect, src, src.Bounds().Min, draw.Src)
	}
	if ctx.Err() != nil {
		return nil
	}
	return &terminalImage{size: rgba.Rect.Size(), pixels: rgba}
}

func decodePreview(ctx context.Context, data []byte) *image.RGBA {
	return decodeThumbnail(ctx, data, image.Pt(192, 144))
}

func decodeThumbnail(ctx context.Context, data []byte, limit image.Point) *image.RGBA {
	src := decodeImage(ctx, data)
	if src == nil {
		return nil
	}
	size := src.Bounds().Size()
	w, h := fitImage(size.X, size.Y, min(limit.X, size.X), min(limit.Y, size.Y))
	mini := image.NewRGBA(image.Rect(0, 0, w, h))
	if size == mini.Rect.Size() {
		draw.Draw(mini, mini.Bounds(), src, src.Bounds().Min, draw.Src)
	} else {
		draw.CatmullRom.Scale(mini, mini.Bounds(), src, src.Bounds(), draw.Src, nil)
	}
	if ctx.Err() != nil {
		return nil
	}
	return mini
}

// x/image/webp decodes still images. For an animated sticker, wrap only the
// first ANMF frame's padded subchunks as a still WebP. Preserve its offset
// on a transparent canvas and validate the bounds before decoding.
// https://developers.google.com/speed/webp/docs/riff_container
func firstStickerFrame(data []byte, cfg image.Config) image.Image {
	u24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	for rest := data[30:]; len(rest) >= 8; {
		n := int(binary.LittleEndian.Uint32(rest[4:8]))
		if n < 0 || n > len(rest)-8 {
			return nil
		}
		if string(rest[:4]) != "ANMF" {
			if n+n%2 > len(rest)-8 {
				return nil
			}
			rest = rest[8+n+n%2:]
			continue
		}
		if n < 24 {
			return nil
		}
		frame := rest[8 : 8+n]
		x, y := 2*u24(frame), 2*u24(frame[3:])
		w, h := 1+u24(frame[6:]), 1+u24(frame[9:])
		if x+w > cfg.Width || y+h > cfg.Height {
			return nil
		}
		still := make([]byte, 30+len(frame)-16)
		copy(still, data[:30])
		binary.LittleEndian.PutUint32(still[4:], uint32(len(still)-8))
		still[20] = 0
		if string(frame[16:20]) == "ALPH" {
			still[20] = 1 << 4
		}
		copy(still[24:30], frame[6:12])
		copy(still[30:], frame[16:])
		img, err := webp.Decode(bytes.NewReader(still))
		if err != nil || img.Bounds().Size() != image.Pt(w, h) {
			return nil
		}
		if w == cfg.Width && h == cfg.Height {
			return img
		}
		canvas := image.NewRGBA(image.Rect(0, 0, cfg.Width, cfg.Height))
		draw.Draw(canvas, image.Rect(x, y, x+w, y+h), img, image.Point{}, draw.Src)
		return canvas
	}
	return nil
}

func fitImage(w, h, maxW, maxH int) (int, int) {
	if w*maxH > h*maxW {
		return maxW, max(1, (h*maxW+w/2)/w)
	}
	return max(1, (w*maxH+h/2)/h), maxH
}

type imageTile struct {
	cols, rows int
	cells      []pixel
	crop       image.Rectangle
}

func (t *imageTile) resize(entry *preview, cols, rows int, mono bool) {
	src := entry.image
	t.scale(src, src.Rect, cols, rows, mono)
}

func (t *imageTile) scale(src *image.RGBA, crop image.Rectangle, cols, rows int, mono bool) {
	w, h := fitImage(crop.Dx(), crop.Dy(), cols, rows*2)
	h = (h + 1) / 2
	if t.cols == w && t.rows == h && t.crop == crop {
		return
	}
	t.cols, t.rows, t.crop = w, h, crop
	t.cells = make([]pixel, w*h)
	dst := image.NewRGBA(image.Rect(0, 0, w, h*2))
	draw.BiLinear.Scale(dst, dst.Bounds(), src, crop, draw.Src, nil)
	for y := range h {
		for x := range w {
			upper, lower := dst.RGBAAt(x, 2*y), dst.RGBAAt(x, 2*y+1)
			cell := pixel{r: ' ', style: styleText}
			switch {
			case upper.A == 0 && lower.A == 0:
			case mono:
				const ramp = " .:-=+*#%@"
				light := func(c color.RGBA) int { return 3*int(c.R) + 6*int(c.G) + int(c.B) }
				cell.r = rune(ramp[(light(upper)+light(lower))*len(ramp)/5120])
			default:
				fg, bg := composite(upper), composite(lower)
				cell = pixel{r: fg + 1, style: styleImage, lower: uint8(bg >> 16), extra: uint16(bg)}
			}
			t.cells[y*w+x] = cell
		}
	}
}

// RGBA components are already premultiplied by alpha.
func composite(c color.RGBA) int32 {
	inv := 255 - int32(c.A)
	r := int32(c.R) + (backgroundRGB>>16)*inv/255
	g := int32(c.G) + (backgroundRGB>>8&255)*inv/255
	b := int32(c.B) + (backgroundRGB&255)*inv/255
	return r<<16 | g<<8 | b
}

// For indexed terminals, passing every RGB value to tcell would require a
// full palette search and a permanent cache entry per distinct photo color.
// The xterm palette is a regular 6×6×6 cube plus 24 shades of gray.
func (p *palette) imageColor(rgb int32) tcell.Color {
	if p.colorCount >= 1<<24 {
		return tcell.NewHexColor(rgb)
	}
	if p.colorCount < 256 {
		// Leave unusual palettes to tcell, but bound its cache to 4096 keys.
		return tcell.NewHexColor((rgb & 0xf0f0f0) | (rgb >> 4 & 0x0f0f0f))
	}
	level := func(v int) int {
		if v < 48 {
			return 0
		}
		return max(1, (v-35)/40)
	}
	cube := [...]int{0, 95, 135, 175, 215, 255}
	r, g, b := int(rgb>>16), int(rgb>>8&255), int(rgb&255)
	ri, gi, bi := level(r), level(g), level(b)
	gray := min(23, max(0, ((r+g+b)/3-3)/10))
	v := 8 + gray*10
	sq := func(x int) int { return x * x }
	if sq(r-v)+sq(g-v)+sq(b-v) < sq(r-cube[ri])+sq(g-cube[gi])+sq(b-cube[bi]) {
		return tcell.PaletteColor(232 + gray)
	}
	return tcell.PaletteColor(16 + 36*ri + 6*gi + bi)
}
