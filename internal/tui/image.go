package tui

import (
	"bytes"
	"context"
	"encoding/binary"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"runtime"
	"sync"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
	"golang.org/x/image/bmp"
	"golang.org/x/image/draw"
	"golang.org/x/image/webp"
)

// Check dimensions before allocating the raster. The same limits apply
// to embedded previews and the attachment opened in the viewer.
func decodeImage(ctx context.Context, data []byte) image.Image {
	return decodeBoundedImage(ctx, data, model.MaxImageBytes)
}

func decodeBoundedImage(ctx context.Context, data []byte, maxBytes int) image.Image {
	if len(data) == 0 || len(data) > maxBytes || ctx.Err() != nil {
		return nil
	}
	cfg, format, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width < 1 || cfg.Height < 1 || cfg.Width > 8192 || cfg.Height > 8192 ||
		cfg.Width*cfg.Height > model.MaxImagePixels {
		return nil
	}
	var src image.Image
	switch format {
	case "jpeg":
		src, err = jpeg.Decode(bytes.NewReader(data))
	case "png":
		src, err = png.Decode(bytes.NewReader(data))
	case "bmp":
		if maxBytes != maxClipboardImageBytes {
			return nil
		}
		src, err = bmp.Decode(bytes.NewReader(data))
	case "webp":
		if len(data) >= 30 && string(data[12:16]) == "VP8X" && data[20]&2 != 0 {
			src = firstStickerFrame(data, cfg)
		} else {
			src, err = webp.Decode(bytes.NewReader(data))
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
	return nativeImageHint(ctx, src, kitty, false)
}

func nativeImageHint(ctx context.Context, src image.Image, kitty, knownOpaque bool) *terminalImage {
	if src == nil || ctx.Err() != nil {
		return nil
	}
	if kitty {
		return encodeTerminalImageHint(ctx, src, knownOpaque)
	}
	rgba, ok := src.(*image.RGBA)
	if !ok {
		rgba = image.NewRGBA(src.Bounds())
		switch s := src.(type) {
		case *image.YCbCr:
			if !ycbcrToRGBA(ctx, rgba, s) {
				return nil
			}
		case *image.NYCbCrA:
			if !nycbcraToPremulRGBA(ctx, rgba, s) {
				return nil
			}
		default:
			draw.Draw(rgba, rgba.Rect, src, src.Bounds().Min, draw.Src)
		}
	}
	if ctx.Err() != nil {
		return nil
	}
	return &terminalImage{size: rgba.Rect.Size(), pixels: rgba}
}

func decodePreview(ctx context.Context, data []byte) *image.RGBA {
	img, _ := decodeThumbnailMeta(ctx, data, image.Pt(192, 144))
	return img
}

func decodeThumbnail(ctx context.Context, data []byte, limit image.Point) *image.RGBA {
	img, _ := decodeThumbnailMeta(ctx, data, limit)
	return img
}

func decodeThumbnailMeta(ctx context.Context, data []byte, limit image.Point) (*image.RGBA, bool) {
	src := decodeImage(ctx, data)
	if src == nil {
		return nil, false
	}
	return scaleThumbnail(ctx, src, limit)
}

func scaleThumbnail(ctx context.Context, src image.Image, limit image.Point) (*image.RGBA, bool) {
	bounds := src.Bounds()
	size := bounds.Size()
	w, h := fitImage(size.X, size.Y, min(limit.X, size.X), min(limit.Y, size.Y))
	mini := image.NewRGBA(image.Rect(0, 0, w, h))
	if size.X == w && size.Y == h {
		switch s := src.(type) {
		case *image.RGBA:
			copyRGBA(mini, s)
			return mini, rgbaOpaque(mini)
		case *image.YCbCr:
			if !ycbcrToRGBA(ctx, mini, s) {
				return nil, false
			}
			return mini, true
		case *image.NYCbCrA:
			if !nycbcraToPremulRGBA(ctx, mini, s) {
				return nil, false
			}
			return mini, false
		default:
			draw.Draw(mini, mini.Bounds(), src, bounds.Min, draw.Src)
			if ctx.Err() != nil {
				return nil, false
			}
			return mini, rgbaOpaque(mini)
		}
	}

	// Fast parallel integer area-box downscaling for >= 2x reduction.
	// Downscales YCbCr in planar space before color conversion and avoids
	// x/image/draw's generic RGBA64At fallback on NYCbCrA WebP stickers.
	if size.X >= w*2 || size.Y >= h*2 {
		switch s := src.(type) {
		case *image.YCbCr:
			if !boxDownscaleYCbCr(ctx, mini, s) {
				return nil, false
			}
			return mini, true
		case *image.NYCbCrA:
			if !boxDownscaleNYCbCrA(ctx, mini, s) {
				return nil, false
			}
			return mini, false
		case *image.RGBA:
			if !boxDownscaleRGBA(ctx, mini, s) {
				return nil, false
			}
			return mini, rgbaOpaque(mini)
		case *image.NRGBA:
			if !boxDownscaleNRGBA(ctx, mini, s) {
				return nil, false
			}
			return mini, rgbaOpaque(mini)
		}
	}

	// Mild downscale (< 2x): convert NYCbCrA first to avoid 64-bit interface fallback.
	opaque := false
	switch s := src.(type) {
	case *image.YCbCr:
		opaque = true
		if !bilinearYCbCr(ctx, mini, s) {
			return nil, false
		}
		return mini, true
	case *image.NYCbCrA:
		tmp := image.NewRGBA(image.Rect(0, 0, size.X, size.Y))
		if !nycbcraToPremulRGBA(ctx, tmp, s) {
			return nil, false
		}
		src = tmp
	}
	if ctx.Err() != nil {
		return nil, false
	}
	draw.BiLinear.Scale(mini, mini.Bounds(), src, src.Bounds(), draw.Src, nil)
	if ctx.Err() != nil {
		return nil, false
	}
	if !opaque {
		opaque = rgbaOpaque(mini)
	}
	return mini, opaque
}

func parallelRows(ctx context.Context, rows int, minWork int, fn func(start, end int)) bool {
	if ctx.Err() != nil {
		return false
	}
	workers := min(4, runtime.GOMAXPROCS(0))
	if workers <= 1 || rows < 16 || minWork < 128<<10 {
		fn(0, rows)
		return ctx.Err() == nil
	}
	if workers > rows/4 {
		workers = max(1, rows/4)
	}
	var wg sync.WaitGroup
	step := (rows + workers - 1) / workers
	for start := 0; start < rows; start += step {
		end := min(rows, start+step)
		wg.Add(1)
		go func(s, e int) {
			defer wg.Done()
			fn(s, e)
		}(start, end)
	}
	wg.Wait()
	return ctx.Err() == nil
}

func copyRGBA(dst, src *image.RGBA) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	rowBytes := w * 4
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	for y := range h {
		soff := (minY+y-src.Rect.Min.Y)*src.Stride + (minX-src.Rect.Min.X)*4
		doff := y * dst.Stride
		copy(dst.Pix[doff:doff+rowBytes], src.Pix[soff:soff+rowBytes])
	}
}

func rgbaOpaque(img *image.RGBA) bool {
	pix := img.Pix
	for i := 3; i < len(pix); i += 4 {
		if pix[i] != 0xff {
			return false
		}
	}
	return true
}

// Inline exact port of image/color.YCbCrToRGB for tight inner loops.
func ycbcrPixel(y, cb, cr uint8) (uint8, uint8, uint8) {
	yy1 := int32(y) * 0x10101
	cb1 := int32(cb) - 128
	cr1 := int32(cr) - 128

	r := yy1 + 91881*cr1
	if uint32(r)&0xff000000 == 0 {
		r >>= 16
	} else {
		r = ^(r >> 31)
	}
	g := yy1 - 22554*cb1 - 46802*cr1
	if uint32(g)&0xff000000 == 0 {
		g >>= 16
	} else {
		g = ^(g >> 31)
	}
	b := yy1 + 116130*cb1
	if uint32(b)&0xff000000 == 0 {
		b >>= 16
	} else {
		b = ^(b >> 31)
	}
	return uint8(r), uint8(g), uint8(b)
}

func chromaShifts(ratio image.YCbCrSubsampleRatio) (sx, sy uint, ok bool) {
	switch ratio {
	case image.YCbCrSubsampleRatio444:
		return 0, 0, true
	case image.YCbCrSubsampleRatio422:
		return 1, 0, true
	case image.YCbCrSubsampleRatio420:
		return 1, 1, true
	case image.YCbCrSubsampleRatio440:
		return 0, 1, true
	case image.YCbCrSubsampleRatio411:
		return 2, 0, true
	case image.YCbCrSubsampleRatio410:
		return 2, 1, true
	default:
		return 0, 0, false
	}
}

func ycbcrToRGBA(ctx context.Context, dst *image.RGBA, src *image.YCbCr) bool {
	sx, sy, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Src)
		return ctx.Err() == nil
	}
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	return parallelRows(ctx, h, w*h, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			syIdx := minY + dy
			yRow := src.Y[src.YOffset(minX, syIdx):]
			cOff := src.COffset(minX, syIdx)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			dRow := dst.Pix[dy*dst.Stride:]
			cBase := minX >> sx
			for dx := range w {
				cx := ((minX + dx) >> sx) - cBase
				r, g, b := ycbcrPixel(yRow[dx], cbRow[cx], crRow[cx])
				o := dx * 4
				dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = r, g, b, 0xff
			}
			_ = sy
		}
	})
}

func nycbcraToPremulRGBA(ctx context.Context, dst *image.RGBA, src *image.NYCbCrA) bool {
	sx, _, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		draw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, draw.Src)
		return ctx.Err() == nil
	}
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	return parallelRows(ctx, h, w*h, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			syIdx := minY + dy
			yRow := src.Y[src.YOffset(minX, syIdx):]
			aRow := src.A[src.AOffset(minX, syIdx):]
			cOff := src.COffset(minX, syIdx)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			dRow := dst.Pix[dy*dst.Stride:]
			cBase := minX >> sx
			for dx := range w {
				a := uint32(aRow[dx])
				o := dx * 4
				if a == 0 {
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = 0, 0, 0, 0
					continue
				}
				cx := ((minX + dx) >> sx) - cBase
				if a == 0xff {
					r, g, b := ycbcrPixel(yRow[dx], cbRow[cx], crRow[cx])
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = r, g, b, 0xff
				} else {
					// Match Go's color.NYCbCrA.RGBA() 16-bit premultiplication bit-for-bit.
					yy1 := int32(yRow[dx]) * 0x10101
					cb1 := int32(cbRow[cx]) - 128
					cr1 := int32(crRow[cx]) - 128
					r := yy1 + 91881*cr1
					if uint32(r)&0xff000000 == 0 {
						r >>= 8
					} else {
						r = ^(r >> 31) & 0xffff
					}
					g := yy1 - 22554*cb1 - 46802*cr1
					if uint32(g)&0xff000000 == 0 {
						g >>= 8
					} else {
						g = ^(g >> 31) & 0xffff
					}
					b := yy1 + 116130*cb1
					if uint32(b)&0xff000000 == 0 {
						b >>= 8
					} else {
						b = ^(b >> 31) & 0xffff
					}
					a1 := a * 0x101
					r16 := uint32(r) * a1 / 0xffff
					g16 := uint32(g) * a1 / 0xffff
					b16 := uint32(b) * a1 / 0xffff
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = uint8(r16>>8), uint8(g16>>8), uint8(b16>>8), uint8(a)
				}
			}
		}
	})
}

// boxDownscaleYCbCr averages Y, Cb, Cr directly in planar YCbCr space and
// converts only the tiny destination pixels to RGB.
func boxDownscaleYCbCr(ctx context.Context, dst *image.RGBA, src *image.YCbCr) bool {
	sx, sy, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		draw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
		return ctx.Err() == nil
	}
	srcW, srcH := src.Rect.Dx(), src.Rect.Dy()
	dstW, dstH := dst.Rect.Dx(), dst.Rect.Dy()
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	yBase := src.YOffset(minX, minY)
	yStride := src.YStride
	cStride := src.CStride

	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	cx0s := make([]int, dstW)
	cx1s := make([]int, dstW)
	cMinX := minX >> sx
	cMaxX := (minX + srcW - 1) >> sx
	for dx := range dstW {
		x0 := dx * srcW / dstW
		x1 := max(x0+1, (dx+1)*srcW/dstW)
		x0s[dx], x1s[dx] = x0, x1
		cx0 := ((minX + x0) >> sx) - cMinX
		cx1 := max(cx0+1, min(cMaxX-cMinX+1, ((minX+x1-1)>>sx)-cMinX+1))
		cx0s[dx], cx1s[dx] = cx0, cx1
	}
	cMinY := minY >> sy
	cMaxY := (minY + srcH - 1) >> sy
	cBase := src.COffset(minX, minY)

	return parallelRows(ctx, dstH, srcW*srcH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&7 == 0 && ctx.Err() != nil {
				return
			}
			y0 := dy * srcH / dstH
			y1 := max(y0+1, (dy+1)*srcH/dstH)
			cy0 := ((minY + y0) >> sy) - cMinY
			cy1 := max(cy0+1, min(cMaxY-cMinY+1, ((minY+y1-1)>>sy)-cMinY+1))
			dRow := dst.Pix[dy*dst.Stride:]
			for dx := range dstW {
				x0, x1 := x0s[dx], x1s[dx]
				var sumY uint32
				for yy := y0; yy < y1; yy++ {
					row := src.Y[yBase+yy*yStride+x0 : yBase+yy*yStride+x1]
					for _, v := range row {
						sumY += uint32(v)
					}
				}
				yCnt := uint32((y1 - y0) * (x1 - x0))
				avgY := uint8((sumY + yCnt/2) / yCnt)

				cx0, cx1 := cx0s[dx], cx1s[dx]
				var sumCb, sumCr uint32
				for cy := cy0; cy < cy1; cy++ {
					off := cBase + cy*cStride
					cbRow := src.Cb[off+cx0 : off+cx1]
					crRow := src.Cr[off+cx0 : off+cx1]
					for i := range cbRow {
						sumCb += uint32(cbRow[i])
						sumCr += uint32(crRow[i])
					}
				}
				cCnt := uint32((cy1 - cy0) * (cx1 - cx0))
				avgCb := uint8((sumCb + cCnt/2) / cCnt)
				avgCr := uint8((sumCr + cCnt/2) / cCnt)

				r, g, b := ycbcrPixel(avgY, avgCb, avgCr)
				o := dx * 4
				dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = r, g, b, 0xff
			}
		}
	})
}

func bilinearYCbCr(ctx context.Context, dst *image.RGBA, src *image.YCbCr) bool {
	sx, sy, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		draw.BiLinear.Scale(dst, dst.Bounds(), src, src.Bounds(), draw.Src, nil)
		return ctx.Err() == nil
	}
	srcW, srcH := src.Rect.Dx(), src.Rect.Dy()
	dstW, dstH := dst.Rect.Dx(), dst.Rect.Dy()
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	return parallelRows(ctx, dstH, dstW*dstH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			syIdx := minY + dy*srcH/dstH
			yRow := src.Y[src.YOffset(minX, syIdx):]
			cOff := src.COffset(minX, syIdx)
			cbRow := src.Cb[cOff:]
			crRow := src.Cr[cOff:]
			dRow := dst.Pix[dy*dst.Stride:]
			cBase := minX >> sx
			for dx := range dstW {
				x := dx * srcW / dstW
				cx := ((minX + x) >> sx) - cBase
				r, g, b := ycbcrPixel(yRow[x], cbRow[cx], crRow[cx])
				o := dx * 4
				dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = r, g, b, 0xff
			}
			_ = sy
		}
	})
}

// boxDownscaleNYCbCrA downscales WebP images with straight alpha directly from
// Y/Cb/Cr/A planes into premultiplied RGBA without interface calls.
func boxDownscaleNYCbCrA(ctx context.Context, dst *image.RGBA, src *image.NYCbCrA) bool {
	sx, _, ok := chromaShifts(src.SubsampleRatio)
	if !ok {
		tmp := image.NewRGBA(image.Rect(0, 0, src.Rect.Dx(), src.Rect.Dy()))
		draw.Draw(tmp, tmp.Bounds(), src, src.Bounds().Min, draw.Src)
		return boxDownscaleRGBA(ctx, dst, tmp)
	}
	srcW, srcH := src.Rect.Dx(), src.Rect.Dy()
	dstW, dstH := dst.Rect.Dx(), dst.Rect.Dy()
	minX, minY := src.Rect.Min.X, src.Rect.Min.Y
	cBaseX := minX >> sx

	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	for dx := range dstW {
		x0 := dx * srcW / dstW
		x1 := max(x0+1, (dx+1)*srcW/dstW)
		x0s[dx], x1s[dx] = x0, x1
	}

	return parallelRows(ctx, dstH, srcW*srcH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&7 == 0 && ctx.Err() != nil {
				return
			}
			y0 := dy * srcH / dstH
			y1 := max(y0+1, (dy+1)*srcH/dstH)
			dRow := dst.Pix[dy*dst.Stride:]
			for dx := range dstW {
				x0, x1 := x0s[dx], x1s[dx]
				var sumR, sumG, sumB, sumA uint64
				for yy := y0; yy < y1; yy++ {
					syIdx := minY + yy
					yRow := src.Y[src.YOffset(minX, syIdx):]
					aRow := src.A[src.AOffset(minX, syIdx):]
					cOff := src.COffset(minX, syIdx)
					cbRow := src.Cb[cOff:]
					crRow := src.Cr[cOff:]
					for xx := x0; xx < x1; xx++ {
						a := uint64(aRow[xx])
						if a == 0 {
							continue
						}
						cx := ((minX + xx) >> sx) - cBaseX
						r, g, b := ycbcrPixel(yRow[xx], cbRow[cx], crRow[cx])
						sumR += uint64(r) * a
						sumG += uint64(g) * a
						sumB += uint64(b) * a
						sumA += a
					}
				}
				o := dx * 4
				if sumA == 0 {
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = 0, 0, 0, 0
					continue
				}
				cnt := uint64((y1 - y0) * (x1 - x0))
				denom := cnt * 255
				dRow[o] = uint8((sumR + denom/2) / denom)
				dRow[o+1] = uint8((sumG + denom/2) / denom)
				dRow[o+2] = uint8((sumB + denom/2) / denom)
				dRow[o+3] = uint8((sumA + cnt/2) / cnt)
			}
		}
	})
}

func boxDownscaleRGBA(ctx context.Context, dst, src *image.RGBA) bool {
	srcW, srcH := src.Rect.Dx(), src.Rect.Dy()
	dstW, dstH := dst.Rect.Dx(), dst.Rect.Dy()
	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	for dx := range dstW {
		x0 := dx * srcW / dstW
		x1 := max(x0+1, (dx+1)*srcW/dstW)
		x0s[dx], x1s[dx] = x0, x1
	}
	return parallelRows(ctx, dstH, srcW*srcH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&7 == 0 && ctx.Err() != nil {
				return
			}
			y0 := dy * srcH / dstH
			y1 := max(y0+1, (dy+1)*srcH/dstH)
			dRow := dst.Pix[dy*dst.Stride:]
			for dx := range dstW {
				x0, x1 := x0s[dx], x1s[dx]
				var sumR, sumG, sumB, sumA uint32
				for yy := y0; yy < y1; yy++ {
					row := src.Pix[yy*src.Stride+x0*4 : yy*src.Stride+x1*4]
					for i := 0; i < len(row); i += 4 {
						sumR += uint32(row[i])
						sumG += uint32(row[i+1])
						sumB += uint32(row[i+2])
						sumA += uint32(row[i+3])
					}
				}
				cnt := uint32((y1 - y0) * (x1 - x0))
				half := cnt / 2
				o := dx * 4
				dRow[o] = uint8((sumR + half) / cnt)
				dRow[o+1] = uint8((sumG + half) / cnt)
				dRow[o+2] = uint8((sumB + half) / cnt)
				dRow[o+3] = uint8((sumA + half) / cnt)
			}
		}
	})
}

func boxDownscaleNRGBA(ctx context.Context, dst *image.RGBA, src *image.NRGBA) bool {
	srcW, srcH := src.Rect.Dx(), src.Rect.Dy()
	dstW, dstH := dst.Rect.Dx(), dst.Rect.Dy()
	x0s := make([]int, dstW)
	x1s := make([]int, dstW)
	for dx := range dstW {
		x0 := dx * srcW / dstW
		x1 := max(x0+1, (dx+1)*srcW/dstW)
		x0s[dx], x1s[dx] = x0, x1
	}
	return parallelRows(ctx, dstH, srcW*srcH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&7 == 0 && ctx.Err() != nil {
				return
			}
			y0 := dy * srcH / dstH
			y1 := max(y0+1, (dy+1)*srcH/dstH)
			dRow := dst.Pix[dy*dst.Stride:]
			for dx := range dstW {
				x0, x1 := x0s[dx], x1s[dx]
				var sumR, sumG, sumB, sumA uint64
				for yy := y0; yy < y1; yy++ {
					row := src.Pix[yy*src.Stride+x0*4 : yy*src.Stride+x1*4]
					for i := 0; i < len(row); i += 4 {
						a := uint64(row[i+3])
						if a == 0 {
							continue
						}
						sumR += uint64(row[i]) * a
						sumG += uint64(row[i+1]) * a
						sumB += uint64(row[i+2]) * a
						sumA += a
					}
				}
				o := dx * 4
				if sumA == 0 {
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = 0, 0, 0, 0
					continue
				}
				cnt := uint64((y1 - y0) * (x1 - x0))
				denom := cnt * 255
				dRow[o] = uint8((sumR + denom/2) / denom)
				dRow[o+1] = uint8((sumG + denom/2) / denom)
				dRow[o+2] = uint8((sumB + denom/2) / denom)
				dRow[o+3] = uint8((sumA + cnt/2) / cnt)
			}
		}
	})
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
	mono       bool
	cells      []pixel
	crop       image.Rectangle
}

func (t *imageTile) measure(entry *preview, cols, rows int) (int, int) {
	src := entry.image
	w, h := fitImage(src.Rect.Dx(), src.Rect.Dy(), cols, rows*2)
	h = (h + 1) / 2
	return w, h
}

func (t *imageTile) resize(entry *preview, cols, rows int, mono bool) {
	src := entry.image
	t.scale(src, src.Rect, cols, rows, mono)
}

func (t *imageTile) scale(src *image.RGBA, crop image.Rectangle, cols, rows int, mono bool) {
	srcW, srcH := crop.Dx(), crop.Dy()
	if srcW <= 0 || srcH <= 0 {
		return
	}
	w, h := fitImage(srcW, srcH, cols, rows*2)
	h = (h + 1) / 2
	if t.cols == w && t.rows == h && t.crop == crop && t.mono == mono && len(t.cells) == w*h {
		return
	}
	t.cols, t.rows, t.crop, t.mono = w, h, crop, mono
	need := w * h
	if cap(t.cells) >= need {
		t.cells = t.cells[:need]
	} else {
		t.cells = make([]pixel, need)
	}
	// Fused zero-intermediate-RGBA integer area/box sampling directly into
	// t.cells.
	dstH := h * 2
	pix := src.Pix
	stride := src.Stride
	baseX := crop.Min.X - src.Rect.Min.X
	baseY := crop.Min.Y - src.Rect.Min.Y
	const ramp = " .:-=+*#%@"

	sample := func(dx, dy int) color.RGBA {
		x0 := baseX + dx*srcW/w
		x1 := max(x0+1, baseX+(dx+1)*srcW/w)
		y0 := baseY + dy*srcH/dstH
		y1 := max(y0+1, baseY+(dy+1)*srcH/dstH)
		if x1-x0 == 1 && y1-y0 == 1 {
			o := y0*stride + x0*4
			return color.RGBA{R: pix[o], G: pix[o+1], B: pix[o+2], A: pix[o+3]}
		}
		var r, g, b, a uint32
		for yy := y0; yy < y1; yy++ {
			row := pix[yy*stride+x0*4 : yy*stride+x1*4]
			for i := 0; i < len(row); i += 4 {
				r += uint32(row[i])
				g += uint32(row[i+1])
				b += uint32(row[i+2])
				a += uint32(row[i+3])
			}
		}
		cnt := uint32((y1 - y0) * (x1 - x0))
		half := cnt / 2
		return color.RGBA{
			R: uint8((r + half) / cnt),
			G: uint8((g + half) / cnt),
			B: uint8((b + half) / cnt),
			A: uint8((a + half) / cnt),
		}
	}

	for y := range h {
		rowOff := y * w
		yTop, yBot := 2*y, 2*y+1
		for x := range w {
			upper := sample(x, yTop)
			lower := sample(x, yBot)
			cell := pixel{r: ' ', style: styleText}
			switch {
			case upper.A == 0 && lower.A == 0:
			case mono:
				lu := 3*int(upper.R) + 6*int(upper.G) + int(upper.B)
				ll := 3*int(lower.R) + 6*int(lower.G) + int(lower.B)
				cell.r = rune(ramp[(lu+ll)*len(ramp)/5120])
			default:
				fg, bg := composite(upper), composite(lower)
				cell = pixel{r: fg + 1, style: styleImage, lower: uint8(bg >> 16), extra: uint16(bg)}
			}
			t.cells[rowOff+x] = cell
		}
	}
}

// RGBA components are already premultiplied by alpha.
func composite(c color.RGBA) int32 {
	if c.A == 0xff {
		return int32(c.R)<<16 | int32(c.G)<<8 | int32(c.B)
	}
	inv := 255 - int32(c.A)
	r := int32(c.R) + (backgroundRGB>>16)*inv/255
	g := int32(c.G) + (backgroundRGB>>8&255)*inv/255
	b := int32(c.B) + (backgroundRGB&255)*inv/255
	return r<<16 | g<<8 | b
}

var (
	xtermCubeIdx = func() [256]uint8 {
		var t [256]uint8
		for v := range 256 {
			if v >= 48 {
				t[v] = uint8(max(1, (v-35)/40))
			}
		}
		return t
	}()
	xtermCubeVal = [6]int{0, 95, 135, 175, 215, 255}
)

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
	r, g, b := int(rgb>>16), int(rgb>>8&255), int(rgb&255)
	ri, gi, bi := int(xtermCubeIdx[r]), int(xtermCubeIdx[g]), int(xtermCubeIdx[b])
	gray := min(23, max(0, ((r+g+b)/3-3)/10))
	v := 8 + gray*10
	dr, dg, db := r-v, g-v, b-v
	cr, cg, cb := r-xtermCubeVal[ri], g-xtermCubeVal[gi], b-xtermCubeVal[bi]
	if dr*dr+dg*dg+db*db < cr*cr+cg*cg+cb*cb {
		return tcell.PaletteColor(232 + gray)
	}
	return tcell.PaletteColor(16 + 36*ri + 6*gi + bi)
}
