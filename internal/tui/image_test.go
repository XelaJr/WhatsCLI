package tui

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"io"
	"slices"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/demo"
	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func demoSticker(t testing.TB) []byte {
	t.Helper()
	for _, m := range demoAPI(t).Batch.Messages {
		if m.Kind == "sticker" && m.Media != nil {
			return m.Media.Thumbnail
		}
	}
	t.Fatal("missing test sticker")
	return nil
}

// Use the demo WebP as a single frame, shifted two pixels right on a
// slightly wider canvas. The frame carries both ALPH and VP8 subchunks.
func animatedSticker(t testing.TB) []byte {
	t.Helper()
	still := demoSticker(t)
	if len(still) < 30 || string(still[12:16]) != "VP8X" || still[24] > 253 {
		t.Fatal("unexpected demo WebP")
	}
	anim := make([]byte, len(still)+38)
	copy(anim, still[:30])
	binary.LittleEndian.PutUint32(anim[4:], uint32(len(anim)-8))
	anim[20] |= 2
	anim[24] += 2
	copy(anim[30:], "ANIM")
	anim[34] = 6
	copy(anim[44:], "ANMF")
	binary.LittleEndian.PutUint32(anim[48:], uint32(len(anim)-52))
	anim[52] = 1
	copy(anim[58:64], still[24:30])
	copy(anim[68:], still[30:])
	return anim
}

func TestAnimatedStickerAndLimits(t *testing.T) {
	ctx := t.Context()
	still := decodePreview(ctx, demoSticker(t))
	anim := animatedSticker(t)
	frame := decodePreview(ctx, anim)
	if still == nil || frame == nil || frame.Rect.Size() != still.Rect.Size().Add(image.Pt(2, 0)) {
		t.Fatal("invalid first frame")
	}
	for y := range still.Rect.Dy() {
		if frame.RGBAAt(0, y).A != 0 || !bytes.Equal(still.Pix[y*still.Stride:(y+1)*still.Stride],
			frame.Pix[y*frame.Stride+8:(y+1)*frame.Stride]) {
			t.Fatal("lost frame offset or transparency")
		}
	}
	for _, pos := range []int{26, 34, 48, 52, 59, 61} {
		corrupt := slices.Clone(anim)
		corrupt[pos] = 255
		if decodePreview(ctx, corrupt) != nil {
			t.Fatal("accepted invalid animated WebP", pos)
		}
	}
	for _, bad := range [][]byte{nil, []byte("not an image"), anim[:62], make([]byte, model.MaxImageBytes+1)} {
		if decodePreview(ctx, bad) != nil {
			t.Fatal("accepted invalid image")
		}
	}
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if decodePreview(cancelled, anim) != nil {
		t.Fatal("decoded after cancellation")
	}
}

func TestPreviewBoundsAndColorModes(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 600, 300))
	for i := 0; i < len(src.Pix); i += 4 {
		src.Pix[i], src.Pix[i+3] = 255, 255
	}
	mini := decodePreview(t.Context(), encodeTerminalImage(t.Context(), src).data)
	if mini == nil || mini.Rect.Size() != image.Pt(192, 96) {
		t.Fatal("unexpected PNG preview size")
	}
	if composite(color.RGBA{}) != backgroundRGB || composite(mini.RGBAAt(0, 0)) != 0xff0000 {
		t.Fatal("alpha compositing")
	}
	var mono, rgb imageTile
	entry := &preview{image: mini}
	mono.resize(entry, 42, 10, true)
	rgb.resize(entry, 42, 10, false)
	if mono.rows != 10 || mono.cols != 40 || mono.cells[0].style != styleText || mono.cells[0].r == ' ' ||
		rgb.cells[0].style != styleImage || rgb.cells[0].r != 0xff0001 {
		t.Fatal("preview scale or palette")
	}
}

func TestImagePalette(t *testing.T) {
	p := palette{colorCount: 256}
	// All cube and grayscale colors must round-trip exactly.
	for i := 16; i < 256; i++ {
		col := tcell.PaletteColor(i)
		if got := p.imageColor(col.Hex()); got != col {
			t.Fatalf("palette index %d mapped to %v", i, got)
		}
	}
	p.colorCount = 16
	if p.imageColor(0x123456).Hex() != 0x113355 {
		t.Fatal("unbounded palette")
	}
	p.colorCount = 1 << 24
	if p.imageColor(0x123456).Hex() != 0x123456 {
		t.Fatal("true color loss")
	}
}

func FuzzDecodePreview(f *testing.F) {
	f.Add(demoSticker(f))
	f.Add(animatedSticker(f))
	f.Add([]byte("RIFF"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if p := decodePreview(t.Context(), data); p != nil {
			if p.Rect.Dx() > 192 || p.Rect.Dy() > 144 || p.Rect.Empty() {
				t.Fatal("unbounded preview")
			}
		}
	})
}

func BenchmarkDecodeThumbnailPhoto(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if img := decodeThumbnail(ctx, full, image.Pt(432, 240)); img == nil {
			b.Fatal("nil thumbnail")
		}
	}
}

func BenchmarkDecodeThumbnailSticker(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:corazon"))
	if err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		if img := decodeThumbnail(ctx, full, image.Pt(144, 160)); img == nil {
			b.Fatal("nil sticker thumbnail")
		}
	}
}

func BenchmarkEncodeTerminalPhotoFull(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	src := decodeImage(ctx, full)
	b.ReportAllocs()
	for b.Loop() {
		if img := encodeTerminalImage(ctx, src); img == nil {
			b.Fatal("nil terminal image")
		}
	}
}

func BenchmarkEncodeTerminalStickerFull(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:corazon"))
	if err != nil {
		b.Fatal(err)
	}
	src := decodeImage(ctx, full)
	b.ReportAllocs()
	for b.Loop() {
		if img := encodeTerminalImage(ctx, src); img == nil {
			b.Fatal("nil terminal sticker")
		}
	}
}

func BenchmarkEncodeTerminalInlineThumb(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	mini := decodeThumbnail(ctx, full, image.Pt(360, 240))
	b.ReportAllocs()
	for b.Loop() {
		if img := encodeTerminalImage(ctx, mini); img == nil {
			b.Fatal("nil inline thumb")
		}
	}
}

func BenchmarkKittyTransmitFullPhoto(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	pic := encodeTerminalImage(ctx, decodeImage(ctx, full))
	b.ReportAllocs()
	for b.Loop() {
		tx := transmission{id: 1, terminalImage: pic}
		for tx.offset < len(tx.data) {
			if err := tx.write(io.Discard, burstBytes); err != nil {
				b.Fatal(err)
			}
		}
	}
}

func BenchmarkImageTileResize(b *testing.B) {
	ctx := b.Context()
	full, err := (demo.Transport{}).DownloadImage(ctx, []byte("demo:faro"))
	if err != nil {
		b.Fatal(err)
	}
	entry := &preview{image: decodePreview(ctx, full)}
	b.ReportAllocs()
	for b.Loop() {
		var tile imageTile
		tile.resize(entry, 80, 24, false)
	}
}
