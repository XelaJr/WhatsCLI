package tui

import (
	"cmp"
	"context"
	"image"
	"slices"
	"strconv"
	"sync"
)

// fillRGBARow fills a contiguous slice of RGBA pixels with a solid opaque color
// using doubling copy for memory-bandwidth speed.
func fillRGBARow(dst []byte, r, g, b byte) {
	if len(dst) < 4 {
		return
	}
	dst[0], dst[1], dst[2], dst[3] = r, g, b, 0xff
	for filled := 4; filled < len(dst); filled *= 2 {
		copy(dst[filled:], dst[:filled])
	}
}

// fillRGBABorder fills everything in dst outside inner with the opaque background.
func fillRGBABorder(dst *image.RGBA, inner image.Rectangle, bgR, bgG, bgB byte) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	rowBytes := w * 4
	if inner.Empty() {
		if w > 0 && h > 0 {
			fillRGBARow(dst.Pix[:rowBytes], bgR, bgG, bgB)
			first := dst.Pix[:rowBytes]
			for y := 1; y < h; y++ {
				copy(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], first)
			}
		}
		return
	}
	inMinX := inner.Min.X - dst.Rect.Min.X
	inMaxX := inner.Max.X - dst.Rect.Min.X
	inMinY := inner.Min.Y - dst.Rect.Min.Y
	inMaxY := inner.Max.Y - dst.Rect.Min.Y

	if inMinY > 0 || inMaxY < h {
		var solid []byte
		if inMinY > 0 {
			solid = dst.Pix[:rowBytes]
			fillRGBARow(solid, bgR, bgG, bgB)
			for y := 1; y < inMinY; y++ {
				copy(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], solid)
			}
		}
		if inMaxY < h {
			if solid == nil {
				solid = dst.Pix[inMaxY*dst.Stride : inMaxY*dst.Stride+rowBytes]
				fillRGBARow(solid, bgR, bgG, bgB)
				for y := inMaxY + 1; y < h; y++ {
					copy(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], solid)
				}
			} else {
				for y := inMaxY; y < h; y++ {
					copy(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], solid)
				}
			}
		}
	}
	if inMinX > 0 {
		leftBytes := inMinX * 4
		first := dst.Pix[inMinY*dst.Stride : inMinY*dst.Stride+leftBytes]
		fillRGBARow(first, bgR, bgG, bgB)
		for y := inMinY + 1; y < inMaxY; y++ {
			copy(dst.Pix[y*dst.Stride:y*dst.Stride+leftBytes], first)
		}
	}
	if inMaxX < w {
		off := inMaxX * 4
		rightBytes := (w - inMaxX) * 4
		first := dst.Pix[inMinY*dst.Stride+off : inMinY*dst.Stride+off+rightBytes]
		fillRGBARow(first, bgR, bgG, bgB)
		for y := inMinY + 1; y < inMaxY; y++ {
			copy(dst.Pix[y*dst.Stride+off:y*dst.Stride+off+rightBytes], first)
		}
	}
}

// scaleOverBackground composites src[crop] into dst[rect] over the opaque RGB
// background in a single parallel integer pass without float64 scratch buffers.
func scaleOverBackground(ctx context.Context, dst *image.RGBA, rect image.Rectangle, src *image.RGBA, crop image.Rectangle, bgR, bgG, bgB byte) bool {
	rect = rect.Intersect(dst.Rect)
	crop = crop.Intersect(src.Rect)
	fillRGBABorder(dst, rect, bgR, bgG, bgB)
	if rect.Empty() || crop.Empty() {
		return ctx.Err() == nil
	}
	dstW, dstH := rect.Dx(), rect.Dy()
	srcW, srcH := crop.Dx(), crop.Dy()
	dstBaseX := rect.Min.X - dst.Rect.Min.X
	dstBaseY := rect.Min.Y - dst.Rect.Min.Y
	srcBaseX := crop.Min.X - src.Rect.Min.X
	srcBaseY := crop.Min.Y - src.Rect.Min.Y
	bgR32, bgG32, bgB32 := uint32(bgR), uint32(bgG), uint32(bgB)

	// Fast path 1: exact 1:1 copy + alpha composite over background.
	if dstW == srcW && dstH == srcH {
		return parallelRows(ctx, dstH, dstW*dstH, func(start, end int) {
			for dy := start; dy < end; dy++ {
				if dy&31 == 0 && ctx.Err() != nil {
					return
				}
				sRow := src.Pix[(srcBaseY+dy)*src.Stride+srcBaseX*4 : (srcBaseY+dy)*src.Stride+(srcBaseX+dstW)*4]
				dRow := dst.Pix[(dstBaseY+dy)*dst.Stride+dstBaseX*4 : (dstBaseY+dy)*dst.Stride+(dstBaseX+dstW)*4]
				for i := 0; i < len(sRow); i += 4 {
					a := sRow[i+3]
					switch a {
					case 0xff:
						dRow[i], dRow[i+1], dRow[i+2], dRow[i+3] = sRow[i], sRow[i+1], sRow[i+2], 0xff
					case 0:
						dRow[i], dRow[i+1], dRow[i+2], dRow[i+3] = bgR, bgG, bgB, 0xff
					default:
						inv := 255 - uint32(a)
						dRow[i] = min(255, sRow[i]+uint8((bgR32*inv+127)/255))
						dRow[i+1] = min(255, sRow[i+1]+uint8((bgG32*inv+127)/255))
						dRow[i+2] = min(255, sRow[i+2]+uint8((bgB32*inv+127)/255))
						dRow[i+3] = 0xff
					}
				}
			}
		})
	}

	// Fast path 2: >= 2x reduction uses parallel integer area-box averaging.
	if srcW >= dstW*2 && srcH >= dstH*2 {
		x0s := make([]int, dstW)
		x1s := make([]int, dstW)
		for dx := range dstW {
			x0 := srcBaseX + dx*srcW/dstW
			x1 := max(x0+1, srcBaseX+(dx+1)*srcW/dstW)
			x0s[dx], x1s[dx] = x0, x1
		}
		return parallelRows(ctx, dstH, srcW*srcH, func(start, end int) {
			for dy := start; dy < end; dy++ {
				if dy&15 == 0 && ctx.Err() != nil {
					return
				}
				y0 := srcBaseY + dy*srcH/dstH
				y1 := max(y0+1, srcBaseY+(dy+1)*srcH/dstH)
				dRow := dst.Pix[(dstBaseY+dy)*dst.Stride+dstBaseX*4:]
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
					r := (sumR + half) / cnt
					g := (sumG + half) / cnt
					b := (sumB + half) / cnt
					a := (sumA + half) / cnt
					o := dx * 4
					if a == 255 {
						dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = uint8(r), uint8(g), uint8(b), 0xff
					} else if a == 0 {
						dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = bgR, bgG, bgB, 0xff
					} else {
						inv := 255 - a
						dRow[o] = uint8(min(255, r+(bgR32*inv+127)/255))
						dRow[o+1] = uint8(min(255, g+(bgG32*inv+127)/255))
						dRow[o+2] = uint8(min(255, b+(bgB32*inv+127)/255))
						dRow[o+3] = 0xff
					}
				}
			}
		})
	}

	// Fast path 3: mild downscale (< 2x) or upscale uses parallel 11-bit
	// fixed-point bilinear interpolation directly over the background.
	type colTap struct {
		o0, o1 int
		w1     uint32
	}
	var stackCols [2048]colTap
	cols := stackCols[:0]
	if dstW <= len(stackCols) {
		cols = stackCols[:dstW]
	} else {
		cols = make([]colTap, dstW)
	}
	denX := 2 * dstW
	maxNumX := (srcW - 1) * denX
	for dx := range dstW {
		num := (2*dx+1)*srcW - dstW
		var ix0, ix1 int
		var w1 uint32
		if num <= 0 {
			ix0, ix1 = 0, 0
		} else if num >= maxNumX {
			ix0, ix1 = srcW-1, srcW-1
		} else {
			ix0 = num / denX
			ix1 = ix0 + 1
			w1 = uint32(((num % denX) << 11) / denX)
		}
		cols[dx] = colTap{o0: (srcBaseX + ix0) * 4, o1: (srcBaseX + ix1) * 4, w1: w1}
	}
	denY := 2 * dstH
	maxNumY := (srcH - 1) * denY
	return parallelRows(ctx, dstH, dstW*dstH, func(start, end int) {
		for dy := start; dy < end; dy++ {
			if dy&15 == 0 && ctx.Err() != nil {
				return
			}
			numY := (2*dy+1)*srcH - dstH
			var iy0, iy1 int
			var wy1 uint32
			if numY <= 0 {
				iy0, iy1 = 0, 0
			} else if numY >= maxNumY {
				iy0, iy1 = srcH-1, srcH-1
			} else {
				iy0 = numY / denY
				iy1 = iy0 + 1
				wy1 = uint32(((numY % denY) << 11) / denY)
			}
			wy0 := 2048 - wy1
			row0 := src.Pix[(srcBaseY+iy0)*src.Stride:]
			row1 := src.Pix[(srcBaseY+iy1)*src.Stride:]
			dRow := dst.Pix[(dstBaseY+dy)*dst.Stride+dstBaseX*4:]
			for dx, tap := range cols {
				o0, o1 := tap.o0, tap.o1
				wx1 := tap.w1
				wx0 := 2048 - wx1
				a00, a10, a01, a11 := row0[o0+3], row0[o1+3], row1[o0+3], row1[o1+3]

				r0 := uint32(row0[o0])*wx0 + uint32(row0[o1])*wx1
				r1 := uint32(row1[o0])*wx0 + uint32(row1[o1])*wx1
				r := (r0*wy0 + r1*wy1 + (1 << 21)) >> 22

				g0 := uint32(row0[o0+1])*wx0 + uint32(row0[o1+1])*wx1
				g1 := uint32(row1[o0+1])*wx0 + uint32(row1[o1+1])*wx1
				g := (g0*wy0 + g1*wy1 + (1 << 21)) >> 22

				b0 := uint32(row0[o0+2])*wx0 + uint32(row0[o1+2])*wx1
				b1 := uint32(row1[o0+2])*wx0 + uint32(row1[o1+2])*wx1
				b := (b0*wy0 + b1*wy1 + (1 << 21)) >> 22

				o := dx * 4
				if a00&a10&a01&a11 == 0xff {
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = uint8(r), uint8(g), uint8(b), 0xff
					continue
				}
				a0 := uint32(a00)*wx0 + uint32(a10)*wx1
				a1 := uint32(a01)*wx0 + uint32(a11)*wx1
				a := (a0*wy0 + a1*wy1 + (1 << 21)) >> 22
				if a == 0 {
					dRow[o], dRow[o+1], dRow[o+2], dRow[o+3] = bgR, bgG, bgB, 0xff
				} else {
					inv := 255 - a
					dRow[o] = uint8(min(255, r+(bgR32*inv+127)/255))
					dRow[o+1] = uint8(min(255, g+(bgG32*inv+127)/255))
					dRow[o+2] = uint8(min(255, b+(bgB32*inv+127)/255))
					dRow[o+3] = 0xff
				}
			}
		}
	})
}

// Fast pure-Go DEC Sixel encoder with:
//   - Zero-allocation exact palette detection (<= 255 colors) for lossless graphics
//   - Subsampled RGB555 histogram median-cut palette built ONCE per image
//   - Balanced 3D KD-tree + lazy 32 KiB RGB555 LUT (replaces O(32K * 255) brute force)
//   - Per-6-row active-color [minX..maxX] span tracking in the sixel emitter
//   - Pooled scratch buffers across bands and renders

type sixelColor struct {
	r, g, b uint8
}

type sixelKDNode struct {
	r, g, b     uint8
	idx         uint8
	axis        uint8
	left, right int16
}

type sixelPalette struct {
	colors [255]sixelColor // decoded 0..255 RGB after Sixel 0..100% quantization
	pct    [255]sixelColor // Sixel 0..100% color register values
	count  int
	exact  bool
	// Stack-friendly 512-slot open-addressed table for exact <= 255-color images.
	exactKeys [512]uint32
	exactVals [512]uint8
	exactUsed [512]bool
	// Balanced 3D KD-tree for fast nearest-neighbor queries on quantized photos.
	nodes [255]sixelKDNode
	root  int16
}

type sixelHistBin struct {
	r, g, b uint8
	count   uint32
}

type sixelBox struct {
	start, end int
	rMin, rMax uint8
	gMin, gMax uint8
	bMin, bMax uint8
	total      uint32
}

var (
	sixelHistPool = sync.Pool{
		New: func() any { return new([1 << 15]uint32) },
	}
	sixelLUTPool = sync.Pool{
		New: func() any { return new([1 << 15]uint8) },
	}
	sixelBitsetPool = sync.Pool{
		New: func() any { return new([]byte) },
	}
	sixelIdxPool = sync.Pool{
		New: func() any { return new([]uint8) },
	}
	sixelErrPool = sync.Pool{
		New: func() any { return new([][3]int32) },
	}
)

func sixelHash24(rgb uint32) uint32 {
	return ((rgb * 0x9e3779b1) >> 23) & 511
}

func (p *sixelPalette) setColor(i int, r, g, b uint8) {
	pr := uint8((uint32(r)*100 + 127) / 255)
	pg := uint8((uint32(g)*100 + 127) / 255)
	pb := uint8((uint32(b)*100 + 127) / 255)
	p.pct[i] = sixelColor{pr, pg, pb}
	p.colors[i] = sixelColor{
		r: uint8(uint32(pr) * 255 / 100),
		g: uint8(uint32(pg) * 255 / 100),
		b: uint8(uint32(pb) * 255 / 100),
	}
}

func buildSixelPalette(ctx context.Context, img *image.RGBA) *sixelPalette {
	if ctx.Err() != nil {
		return nil
	}
	w, h := img.Rect.Dx(), img.Rect.Dy()
	if w <= 0 || h <= 0 {
		return nil
	}
	pal := &sixelPalette{}

	// Fast exact-color check: bails out within ~300 pixels (< 1 us) on real
	// photos, while capturing synthetic graphics / screenshots losslessly.
	exactOK := true
	for y := range h {
		if y&63 == 0 && ctx.Err() != nil {
			return nil
		}
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for i := 0; i < len(row); i += 4 {
			key := uint32(row[i])<<16 | uint32(row[i+1])<<8 | uint32(row[i+2])
			slot := sixelHash24(key)
			found := false
			for pal.exactUsed[slot] {
				if pal.exactKeys[slot] == key {
					found = true
					break
				}
				slot = (slot + 1) & 511
			}
			if found {
				continue
			}
			if pal.count >= 255 {
				exactOK = false
				goto buildQuantized
			}
			idx := pal.count
			pal.exactUsed[slot] = true
			pal.exactKeys[slot] = key
			pal.exactVals[slot] = uint8(idx)
			pal.setColor(idx, row[i], row[i+1], row[i+2])
			pal.count++
		}
	}
	if exactOK && pal.count > 0 {
		pal.exact = true
		return pal
	}

buildQuantized:
	pal.count = 0
	hist := sixelHistPool.Get().(*[1 << 15]uint32)
	clear(hist[:])
	defer sixelHistPool.Put(hist)

	// Subsample up to ~65,536 pixels for fast representative palette statistics.
	step := 1
	for (w/step)*(h/step) > 65536 {
		step++
	}
	step4 := step * 4
	for y := 0; y < h; y += step {
		if y&63 == 0 && ctx.Err() != nil {
			return nil
		}
		row := img.Pix[y*img.Stride : y*img.Stride+w*4]
		for i := 0; i < len(row); i += step4 {
			k := int(row[i]>>3)<<10 | int(row[i+1]>>3)<<5 | int(row[i+2]>>3)
			hist[k]++
		}
	}

	bins := make([]sixelHistBin, 0, 2048)
	for k, c := range hist {
		if c == 0 {
			continue
		}
		r5 := uint8((k >> 10) & 31)
		g5 := uint8((k >> 5) & 31)
		b5 := uint8(k & 31)
		bins = append(bins, sixelHistBin{
			r:     (r5 << 3) | (r5 >> 2),
			g:     (g5 << 3) | (g5 >> 2),
			b:     (b5 << 3) | (b5 >> 2),
			count: c,
		})
	}
	if len(bins) == 0 {
		pal.setColor(0, backgroundRGB>>16, backgroundRGB>>8&255, backgroundRGB&255)
		pal.count = 1
		pal.buildKDTree()
		return pal
	}

	makeBox := func(start, end int) sixelBox {
		b := sixelBox{
			start: start, end: end,
			rMin: 255, gMin: 255, bMin: 255,
		}
		for i := start; i < end; i++ {
			v := bins[i]
			if v.r < b.rMin {
				b.rMin = v.r
			}
			if v.r > b.rMax {
				b.rMax = v.r
			}
			if v.g < b.gMin {
				b.gMin = v.g
			}
			if v.g > b.gMax {
				b.gMax = v.g
			}
			if v.b < b.bMin {
				b.bMin = v.b
			}
			if v.b > b.bMax {
				b.bMax = v.b
			}
			b.total += v.count
		}
		return b
	}

	var boxes [255]sixelBox
	boxes[0] = makeBox(0, len(bins))
	nBoxes := 1

	for nBoxes < 255 {
		bestIdx := -1
		var bestScore uint64
		for i := range nBoxes {
			b := &boxes[i]
			if b.end-b.start < 2 {
				continue
			}
			span := uint64(max(int(b.rMax-b.rMin), int(b.gMax-b.gMin), int(b.bMax-b.bMin)))
			if span == 0 {
				continue
			}
			// Weight color span by bucket pixel count so both large smooth
			// gradients and vivid highlight regions get dedicated registers.
			score := span * span * uint64(b.total)
			if score > bestScore {
				bestScore = score
				bestIdx = i
			}
		}
		if bestIdx < 0 {
			break
		}
		b := boxes[bestIdx]
		dr := int(b.rMax - b.rMin)
		dg := int(b.gMax - b.gMin)
		db := int(b.bMax - b.bMin)
		sub := bins[b.start:b.end]
		switch {
		case dg >= dr && dg >= db:
			slices.SortFunc(sub, func(a, b sixelHistBin) int { return cmp.Compare(a.g, b.g) })
		case dr >= db:
			slices.SortFunc(sub, func(a, b sixelHistBin) int { return cmp.Compare(a.r, b.r) })
		default:
			slices.SortFunc(sub, func(a, b sixelHistBin) int { return cmp.Compare(a.b, b.b) })
		}
		half := b.total / 2
		var acc uint32
		mid := b.start + 1
		for i := b.start; i < b.end-1; i++ {
			acc += bins[i].count
			if acc >= half {
				mid = i + 1
				break
			}
		}
		boxes[bestIdx] = makeBox(b.start, mid)
		boxes[nBoxes] = makeBox(mid, b.end)
		nBoxes++
	}

	for i := range nBoxes {
		b := boxes[i]
		var sumR, sumG, sumB, sumC uint64
		for j := b.start; j < b.end; j++ {
			c := uint64(bins[j].count)
			sumR += uint64(bins[j].r) * c
			sumG += uint64(bins[j].g) * c
			sumB += uint64(bins[j].b) * c
			sumC += c
		}
		if sumC == 0 {
			sumC = 1
		}
		pal.setColor(i, uint8((sumR+sumC/2)/sumC), uint8((sumG+sumC/2)/sumC), uint8((sumB+sumC/2)/sumC))
	}
	pal.count = nBoxes
	pal.buildKDTree()
	return pal
}

func (p *sixelPalette) buildKDTree() {
	var order [255]uint8
	for i := range p.count {
		order[i] = uint8(i)
	}
	nextNode := int16(0)
	var build func(items []uint8) int16
	build = func(items []uint8) int16 {
		if len(items) == 0 {
			return -1
		}
		var rMin, gMin, bMin uint8 = 255, 255, 255
		var rMax, gMax, bMax uint8
		for _, idx := range items {
			c := p.colors[idx]
			if c.r < rMin {
				rMin = c.r
			}
			if c.r > rMax {
				rMax = c.r
			}
			if c.g < gMin {
				gMin = c.g
			}
			if c.g > gMax {
				gMax = c.g
			}
			if c.b < bMin {
				bMin = c.b
			}
			if c.b > bMax {
				bMax = c.b
			}
		}
		dr, dg, db := rMax-rMin, gMax-gMin, bMax-bMin
		var axis uint8
		switch {
		case dg >= dr && dg >= db:
			axis = 1
		case dr >= db:
			axis = 0
		default:
			axis = 2
		}
		// Insertion sort on <= 255 elements is zero-alloc and ultra-fast.
		for i := 1; i < len(items); i++ {
			v := items[i]
			vc := p.colors[v]
			j := i - 1
			for j >= 0 {
				jc := p.colors[items[j]]
				var greater bool
				switch axis {
				case 0:
					greater = jc.r > vc.r
				case 1:
					greater = jc.g > vc.g
				default:
					greater = jc.b > vc.b
				}
				if !greater {
					break
				}
				items[j+1] = items[j]
				j--
			}
			items[j+1] = v
		}
		mid := len(items) / 2
		c := p.colors[items[mid]]
		id := nextNode
		nextNode++
		p.nodes[id] = sixelKDNode{
			r: c.r, g: c.g, b: c.b,
			idx:   items[mid],
			axis:  axis,
			left:  build(items[:mid]),
			right: build(items[mid+1:]),
		}
		return id
	}
	p.root = build(order[:p.count])
}

func (p *sixelPalette) nearest(r, g, b uint8) uint8 {
	bestIdx := uint8(0)
	bestDist := int32(1<<30 - 1)
	rq, gq, bq := int32(r), int32(g), int32(b)
	nodes := &p.nodes

	var search func(id int16)
	search = func(id int16) {
		n := &nodes[id]
		dr := rq - int32(n.r)
		dg := gq - int32(n.g)
		db := bq - int32(n.b)
		if d := dr*dr + dg*dg + db*db; d < bestDist {
			bestDist = d
			bestIdx = n.idx
		}
		var diff int32
		switch n.axis {
		case 0:
			diff = dr
		case 1:
			diff = dg
		default:
			diff = db
		}
		near, far := n.left, n.right
		if diff > 0 {
			near, far = n.right, n.left
		}
		if near >= 0 {
			search(near)
		}
		if far >= 0 && diff*diff < bestDist {
			search(far)
		}
	}
	if p.root >= 0 {
		search(p.root)
	}
	return bestIdx
}

func (p *sixelPalette) exactLookup(r, g, b uint8) uint8 {
	key := uint32(r)<<16 | uint32(g)<<8 | uint32(b)
	slot := sixelHash24(key)
	for p.exactUsed[slot] {
		if p.exactKeys[slot] == key {
			return p.exactVals[slot]
		}
		slot = (slot + 1) & 511
	}
	return 0
}

func appendSixelRun(dst []byte, ch byte, cnt int) []byte {
	if cnt <= 0 {
		return dst
	}
	s := byte(63) + ch
	for ; cnt > 255; cnt -= 255 {
		dst = append(dst, '!', '2', '5', '5', s)
	}
	switch cnt {
	case 1:
		return append(dst, s)
	case 2:
		return append(dst, s, s)
	case 3:
		return append(dst, s, s, s)
	default:
		dst = append(dst, '!')
		dst = strconv.AppendInt(dst, int64(cnt), 10)
		return append(dst, s)
	}
}

func clampByte32(v int32) uint8 {
	if v <= 0 {
		return 0
	}
	if v >= 255 {
		return 255
	}
	return uint8(v)
}

// encodeSixelBand encodes band into a standalone DECSIXEL DCS payload
// (without cursor positioning prefix/suffix so it can be cached across scrolls).
func encodeSixelBand(ctx context.Context, band *image.RGBA, pal *sixelPalette) []byte {
	w, h := band.Rect.Dx(), band.Rect.Dy()
	if w <= 0 || h <= 0 || pal == nil || pal.count == 0 || ctx.Err() != nil {
		return nil
	}

	idxPtr := sixelIdxPool.Get().(*[]uint8)
	indices := *idxPtr
	if cap(indices) < w*h {
		indices = make([]uint8, w*h)
	} else {
		indices = indices[:w*h]
	}
	defer func() {
		*idxPtr = indices
		sixelIdxPool.Put(idxPtr)
	}()

	var used [256]bool
	if pal.exact {
		for y := range h {
			if y&31 == 0 && ctx.Err() != nil {
				return nil
			}
			src := band.Pix[y*band.Stride : y*band.Stride+w*4]
			dst := indices[y*w : (y+1)*w]
			for x := range w {
				o := x * 4
				idx := pal.exactLookup(src[o], src[o+1], src[o+2])
				dst[x] = idx
				used[idx] = true
			}
		}
	} else {
		lut := sixelLUTPool.Get().(*[1 << 15]uint8)
		clear(lut[:])
		defer sixelLUTPool.Put(lut)

		// Floyd-Steinberg error diffusion with lazy 32 KiB RGB555 LUT backed
		// by our 255-node 3D KD-tree.
		needErr := (w + 2) * 2
		errPtr := sixelErrPool.Get().(*[][3]int32)
		errBuf := *errPtr
		if cap(errBuf) < needErr {
			errBuf = make([][3]int32, needErr)
		} else {
			errBuf = errBuf[:needErr]
			clear(errBuf)
		}
		defer func() {
			*errPtr = errBuf
			sixelErrPool.Put(errPtr)
		}()
		cur := errBuf[:w+2]
		next := errBuf[w+2:]
		for y := range h {
			if y&15 == 0 && ctx.Err() != nil {
				return nil
			}
			src := band.Pix[y*band.Stride : y*band.Stride+w*4]
			dst := indices[y*w : (y+1)*w]
			for x := range w {
				o := x * 4
				e := cur[x+1]
				r := clampByte32(int32(src[o]) + e[0]>>4)
				g := clampByte32(int32(src[o+1]) + e[1]>>4)
				b := clampByte32(int32(src[o+2]) + e[2]>>4)
				k := int(r>>3)<<10 | int(g>>3)<<5 | int(b>>3)
				idx1 := lut[k]
				if idx1 == 0 {
					r5 := (r & 0xf8) | (r >> 5)
					g5 := (g & 0xf8) | (g >> 5)
					b5 := (b & 0xf8) | (b >> 5)
					idx1 = pal.nearest(r5, g5, b5) + 1
					lut[k] = idx1
				}
				idx := idx1 - 1
				dst[x] = idx
				used[idx] = true
				pc := pal.colors[idx]
				er := int32(r) - int32(pc.r)
				eg := int32(g) - int32(pc.g)
				eb := int32(b) - int32(pc.b)
				cur[x+2][0] += er * 7
				cur[x+2][1] += eg * 7
				cur[x+2][2] += eb * 7
				next[x][0] += er * 3
				next[x][1] += eg * 3
				next[x][2] += eb * 3
				next[x+1][0] += er * 5
				next[x+1][1] += eg * 5
				next[x+1][2] += eb * 5
				next[x+2][0] += er
				next[x+2][1] += eg
				next[x+2][2] += eb
			}
			cur, next = next, cur
			clear(next)
		}
	}

	// Remap only colors present in this band to contiguous 0..bandColors-1.
	var remap [256]uint8
	var rev [256]uint8
	bandColors := 0
	for i := range pal.count {
		if used[i] {
			remap[i] = uint8(bandColors)
			rev[bandColors] = uint8(i)
			bandColors++
		}
	}

	out := make([]byte, 0, w*h/3+bandColors*16+64)
	// DECSIXEL P2=1 keeps unused bits in the last 6-pixel row transparent so
	// terminals rounding up to a full cell cannot cover the next text line.
	out = append(out, "\x1bP0;1;8q\"1;1;"...)
	out = strconv.AppendInt(out, int64(w), 10)
	out = append(out, ';')
	out = strconv.AppendInt(out, int64(h), 10)
	for i := range bandColors {
		c := pal.pct[rev[i]]
		out = append(out, '#')
		out = strconv.AppendInt(out, int64(i), 10)
		out = append(out, ';', '2', ';')
		out = strconv.AppendInt(out, int64(c.r), 10)
		out = append(out, ';')
		out = strconv.AppendInt(out, int64(c.g), 10)
		out = append(out, ';')
		out = strconv.AppendInt(out, int64(c.b), 10)
	}

	bsPtr := sixelBitsetPool.Get().(*[]byte)
	bitset := *bsPtr
	needBS := w * bandColors
	if cap(bitset) < needBS {
		bitset = make([]byte, needBS)
	} else {
		bitset = bitset[:needBS]
		clear(bitset)
	}
	defer func() {
		*bsPtr = bitset
		sixelBitsetPool.Put(bsPtr)
	}()

	var seen [256]uint16
	var active [256]uint8
	var minX [256]int
	var maxX [256]int
	var gen uint16

	strips := (h + 5) / 6
	for z := range strips {
		if z&7 == 0 && ctx.Err() != nil {
			return nil
		}
		if z > 0 {
			out = append(out, '-')
		}
		gen++
		if gen == 0 {
			clear(seen[:])
			gen = 1
		}
		nActive := 0
		yEnd := min(h, z*6+6)
		for y := z * 6; y < yEnd; y++ {
			mask := byte(1 << uint(y-z*6))
			row := indices[y*w : (y+1)*w]
			for x, orig := range row {
				c := remap[orig]
				if seen[c] != gen {
					seen[c] = gen
					active[nActive] = c
					nActive++
					minX[c], maxX[c] = x, x
				} else {
					if x < minX[c] {
						minX[c] = x
					}
					if x > maxX[c] {
						maxX[c] = x
					}
				}
				bitset[int(c)*w+x] |= mask
			}
		}

		for k := range nActive {
			c := int(active[k])
			if k > 0 {
				out = append(out, '$')
			}
			out = append(out, '#')
			out = strconv.AppendInt(out, int64(c), 10)
			lo, hi := minX[c], maxX[c]
			if lo > 0 {
				out = appendSixelRun(out, 0, lo)
			}
			base := c * w
			prev := bitset[base+lo]
			bitset[base+lo] = 0
			cnt := 1
			for x := lo + 1; x <= hi; x++ {
				ch := bitset[base+x]
				bitset[base+x] = 0
				if ch == prev {
					cnt++
					continue
				}
				out = appendSixelRun(out, prev, cnt)
				prev = ch
				cnt = 1
			}
			if prev != 0 {
				out = appendSixelRun(out, prev, cnt)
			}
		}
	}
	out = append(out, '\x1b', '\\')
	return out
}
