package photowindow

import (
	"fmt"
	"image"
	"image/color"
	"os"

	"golang.org/x/exp/shiny/driver"
	"golang.org/x/exp/shiny/screen"
	"golang.org/x/image/draw"
	"golang.org/x/mobile/event/key"
	"golang.org/x/mobile/event/lifecycle"
	"golang.org/x/mobile/event/mouse"
	"golang.org/x/mobile/event/paint"
	"golang.org/x/mobile/event/size"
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

func (v *view) paint(dst *image.RGBA) {
	draw.Draw(dst, dst.Rect, image.NewUniform(color.RGBA{18, 23, 30, 255}), image.Point{}, draw.Src)
	v.pan(0, 0)
	size := v.image.Rect.Size()
	src := v.image.Rect
	if v.actual {
		src = src.Intersect(image.Rectangle{Min: v.start, Max: v.start.Add(v.frame)})
		size = src.Size()
	} else if size.X > v.frame.X || size.Y > v.frame.Y {
		if size.X*v.frame.Y > size.Y*v.frame.X {
			size = image.Pt(v.frame.X, max(1, size.Y*v.frame.X/size.X))
		} else {
			size = image.Pt(max(1, size.X*v.frame.Y/size.Y), v.frame.Y)
		}
	}
	off := v.frame.Sub(size).Div(2)
	rect := image.Rectangle{Min: off, Max: off.Add(size)}
	if rect.Size() == src.Size() {
		draw.Draw(dst, rect, v.image, src.Min, draw.Over)
	} else {
		draw.BiLinear.Scale(dst, rect, v.image, src, draw.Over, nil)
	}
}

func display(pic *image.RGBA, actual bool) int {
	enableDPI()
	driver.Main(func(s screen.Screen) {
		title := fmt.Sprintf("WhatsCLI    %d × %d    ·    1  100 %%    0  Ajustar    ← →  Cambiar    Esc  Volver", pic.Rect.Dx(), pic.Rect.Dy())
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
			v.paint(buf.RGBA())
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
