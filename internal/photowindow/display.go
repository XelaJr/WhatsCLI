package photowindow

import (
	"fmt"
	"image"
	"os"
	"runtime"
	"sync"

	"golang.org/x/exp/shiny/driver"
	"golang.org/x/exp/shiny/screen"
	"golang.org/x/mobile/event/key"
	"golang.org/x/mobile/event/lifecycle"
	"golang.org/x/mobile/event/mouse"
	"golang.org/x/mobile/event/paint"
	"golang.org/x/mobile/event/size"
)

const (
	bgR = 18
	bgG = 23
	bgB = 30
)

type view struct {
	image  *image.RGBA
	frame  image.Point
	start  image.Point
	actual bool
}

func (v *view) pan(x, y int) {
	limit := v.image.Rect.Size().Sub(v.frame)
	v.start.X = max(0, min(limit.X, v.start.X+x*max(1, v.frame.X/8)))
	v.start.Y = max(0, min(limit.Y, v.start.Y+y*max(1, v.frame.Y/8)))
}

func (v *view) zoom(actual bool) {
	if actual && !v.actual {
		v.start = v.image.Rect.Size().Sub(v.frame).Div(2)
		v.pan(0, 0)
	}
	v.actual = actual
}

func fillRow(dst []byte) {
	if len(dst) < 4 {
		return
	}
	dst[0], dst[1], dst[2], dst[3] = bgR, bgG, bgB, 0xff
	for filled := 4; filled < len(dst); filled *= 2 {
		copy(dst[filled:], dst[:filled])
	}
}

func fillBorder(dst *image.RGBA, inner image.Rectangle) {
	w, h := dst.Rect.Dx(), dst.Rect.Dy()
	rowBytes := w * 4
	if inner.Empty() {
		if w > 0 && h > 0 {
			fillRow(dst.Pix[:rowBytes])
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
			fillRow(solid)
			for y := 1; y < inMinY; y++ {
				copy(dst.Pix[y*dst.Stride:y*dst.Stride+rowBytes], solid)
			}
		}
		if inMaxY < h {
			if solid == nil {
				solid = dst.Pix[inMaxY*dst.Stride : inMaxY*dst.Stride+rowBytes]
				fillRow(solid)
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
		fillRow(first)
		for y := inMinY + 1; y < inMaxY; y++ {
			copy(dst.Pix[y*dst.Stride:y*dst.Stride+leftBytes], first)
		}
	}
	if inMaxX < w {
		off := inMaxX * 4
		rightBytes := (w - inMaxX) * 4
		first := dst.Pix[inMinY*dst.Stride+off : inMinY*dst.Stride+off+rightBytes]
		fillRow(first)
		for y := inMinY + 1; y < inMaxY; y++ {
			copy(dst.Pix[y*dst.Stride+off:y*dst.Stride+off+rightBytes], first)
		}
	}
}

func runParallelRows(rows, work int, fn func(start, end int)) {
	workers := min(4, runtime.GOMAXPROCS(0))
	if workers <= 1 || rows < 16 || work < 128<<10 {
		fn(0, rows)
		return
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
}

type colTap struct {
	o0, o1 int
	w1     uint32
}

var colTapPool = sync.Pool{
	New: func() any { return new([]colTap) },
}

func (v *view) paint(dst *image.RGBA) {
	v.pan(0, 0)
	size := v.image.Rect.Size()
	srcRect := v.image.Rect
	if v.actual {
		srcRect = srcRect.Intersect(image.Rectangle{Min: v.start, Max: v.start.Add(v.frame)})
		size = srcRect.Size()
	} else if size.X > v.frame.X || size.Y > v.frame.Y {
		if size.X*v.frame.Y > size.Y*v.frame.X {
			size = image.Pt(v.frame.X, max(1, size.Y*v.frame.X/size.X))
		} else {
			size = image.Pt(max(1, size.X*v.frame.Y/size.Y), v.frame.Y)
		}
	}
	off := v.frame.Sub(size).Div(2)
	rect := image.Rectangle{Min: off, Max: off.Add(size)}.Intersect(dst.Rect)
	fillBorder(dst, rect)
	if rect.Empty() || srcRect.Empty() {
		return
	}

	src := v.image
	dstW, dstH := rect.Dx(), rect.Dy()
	srcW, srcH := srcRect.Dx(), srcRect.Dy()
	dstBaseX := rect.Min.X - dst.Rect.Min.X
	dstBaseY := rect.Min.Y - dst.Rect.Min.Y
	srcBaseX := srcRect.Min.X - src.Rect.Min.X
	srcBaseY := srcRect.Min.Y - src.Rect.Min.Y

	// Fast path 1: exact 1:1 copy + alpha composite over dark background.
	if dstW == srcW && dstH == srcH {
		runParallelRows(dstH, dstW*dstH, func(start, end int) {
			for dy := start; dy < end; dy++ {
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
						dRow[i] = min(255, sRow[i]+uint8((bgR*inv+127)/255))
						dRow[i+1] = min(255, sRow[i+1]+uint8((bgG*inv+127)/255))
						dRow[i+2] = min(255, sRow[i+2]+uint8((bgB*inv+127)/255))
						dRow[i+3] = 0xff
					}
				}
			}
		})
		return
	}

	// Fast path 2: >= 2x reduction uses parallel integer area-box averaging.
	if srcW >= dstW*2 && srcH >= dstH*2 {
		var stackX0, stackX1 [2048]int
		var x0s, x1s []int
		if dstW <= len(stackX0) {
			x0s, x1s = stackX0[:dstW], stackX1[:dstW]
		} else {
			x0s, x1s = make([]int, dstW), make([]int, dstW)
		}
		for dx := range dstW {
			x0 := srcBaseX + dx*srcW/dstW
			x1 := max(x0+1, srcBaseX+(dx+1)*srcW/dstW)
			x0s[dx], x1s[dx] = x0, x1
		}
		runParallelRows(dstH, srcW*srcH, func(start, end int) {
			for dy := start; dy < end; dy++ {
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
						dRow[o] = uint8(min(255, r+(bgR*inv+127)/255))
						dRow[o+1] = uint8(min(255, g+(bgG*inv+127)/255))
						dRow[o+2] = uint8(min(255, b+(bgB*inv+127)/255))
						dRow[o+3] = 0xff
					}
				}
			}
		})
		return
	}

	// Fast path 3: mild downscale (< 2x) or upscale uses pooled parallel
	// 11-bit fixed-point bilinear interpolation over the dark background.
	tapPtr := colTapPool.Get().(*[]colTap)
	cols := *tapPtr
	if cap(cols) < dstW {
		cols = make([]colTap, dstW)
	} else {
		cols = cols[:dstW]
	}
	defer func() {
		*tapPtr = cols
		colTapPool.Put(tapPtr)
	}()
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
	runParallelRows(dstH, dstW*dstH, func(start, end int) {
		for dy := start; dy < end; dy++ {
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
					dRow[o] = uint8(min(255, r+(bgR*inv+127)/255))
					dRow[o+1] = uint8(min(255, g+(bgG*inv+127)/255))
					dRow[o+2] = uint8(min(255, b+(bgB*inv+127)/255))
					dRow[o+3] = 0xff
				}
			}
		}
	})
}

func display(pic *image.RGBA, actual bool) int {
	enableDPI()
	driver.Main(func(s screen.Screen) {
		title := fmt.Sprintf("WhatsCLI    %d × %d    ·    1  100 %%    0  Ajustar    ← →  Cambiar    Ctrl+C  Copiar    Esc  Volver", pic.Rect.Dx(), pic.Rect.Dy())
		opts := screen.NewWindowOptions{Width: 900, Height: 640, Title: title}
		w, err := s.NewWindow(&opts)
		if err != nil {
			os.Exit(Failed)
		}
		// X11 without a window manager may only send an initial Expose.
		// Any reported size takes precedence over these initial dimensions.
		w.SendFirst(size.Event{WidthPx: opts.Width, HeightPx: opts.Height})
		result := runView(s, w, pic, actual)
		w.Release()
		// Cocoa terminates the process when the driver callback returns.
		// Send the requested action directly from this dedicated child.
		os.Exit(result)
	})
	return Failed
}

func runView(s screen.Screen, w screen.Window, pic *image.RGBA, actual bool) int {
	v := view{image: pic}
	first := true
	var buf screen.Buffer
	var painted bool
	var paintedFrame, paintedStart image.Point
	var paintedActual bool
	defer func() {
		if buf != nil {
			buf.Release()
		}
	}()
	for {
		switch e := w.NextEvent().(type) {
		case lifecycle.Event:
			if e.To == lifecycle.StageDead || e.From == lifecycle.StageFocused && e.To < lifecycle.StageFocused {
				return Closed
			}
			continue
		case size.Event:
			if e.WidthPx < 1 || e.HeightPx < 1 || e.Size() == v.frame {
				continue
			}
			v.frame = e.Size()
			if actual {
				v.zoom(true)
				actual = false
			}
			if v.frame.X > 16384 || v.frame.Y > 16384 || v.frame.X*v.frame.Y > 36<<20 {
				return Failed
			}
			if buf != nil {
				buf.Release()
				buf = nil
			}
			painted = false
			var err error
			buf, err = s.NewBuffer(v.frame)
			if err != nil {
				return Failed
			}
		case key.Event:
			if e.Direction == key.DirRelease {
				continue
			}
			switch e.Code {
			case key.CodeEscape, key.CodeReturnEnter, key.CodeF4:
				return Closed
			case key.CodeF2:
				return HideMedia
			case key.CodeC, key.CodeInsert:
				if e.Modifiers&(key.ModControl|key.ModMeta) != 0 && e.Modifiers&key.ModAlt == 0 {
					return Copy
				}
				continue
			case key.CodeP:
				if e.Modifiers&key.ModControl != 0 {
					return Mask
				}
				continue
			case key.Code1, key.CodeEqualSign:
				v.zoom(true)
			case key.Code0, key.CodeHyphenMinus:
				v.zoom(false)
			case key.CodePageUp:
				return Previous
			case key.CodePageDown:
				return Next
			case key.CodeLeftArrow:
				if !v.actual {
					return Previous
				}
				v.pan(-1, 0)
			case key.CodeRightArrow:
				if !v.actual {
					return Next
				}
				v.pan(1, 0)
			case key.CodeUpArrow:
				v.pan(0, -1)
			case key.CodeDownArrow:
				v.pan(0, 1)
			default:
				continue
			}
		case mouse.Event:
			if e.Direction != mouse.DirPress && e.Direction != mouse.DirStep {
				continue
			}
			switch e.Button {
			case mouse.ButtonLeft:
				v.zoom(!v.actual)
			case mouse.ButtonWheelUp:
				v.pan(0, -1)
			case mouse.ButtonWheelDown:
				v.pan(0, 1)
			case mouse.ButtonWheelLeft:
				v.pan(-1, 0)
			case mouse.ButtonWheelRight:
				v.pan(1, 0)
			default:
				continue
			}
		case paint.Event:
		default:
			continue
		}
		if buf != nil {
			v.pan(0, 0)
			if !painted || paintedFrame != v.frame || paintedStart != v.start || paintedActual != v.actual {
				v.paint(buf.RGBA())
				painted, paintedFrame, paintedStart, paintedActual = true, v.frame, v.start, v.actual
			}
			w.Upload(image.Point{}, buf, buf.Bounds())
			w.Publish()
			if first {
				if _, err := os.Stdout.Write([]byte{1}); err != nil {
					return Failed
				}
				first = false
			}
		}
	}
}
