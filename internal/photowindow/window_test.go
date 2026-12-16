package photowindow

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/color"
	"testing"
)

func TestPixelPipeRejectsBadSizesAndTruncation(t *testing.T) {
	frame := func(w, h uint32, actual byte, payload []byte) *bytes.Reader {
		var header [9]byte
		binary.LittleEndian.PutUint32(header[:4], w)
		binary.LittleEndian.PutUint32(header[4:8], h)
		header[8] = actual
		return bytes.NewReader(append(header[:], payload...))
	}
	for _, invalid := range []*bytes.Reader{
		bytes.NewReader(nil), frame(0, 20, 0, nil), frame(8193, 1, 1, nil),
		frame(8192, 8192, 0, nil), frame(1, 1, 5, make([]byte, 4)), frame(3, 3, 1, make([]byte, 35)),
	} {
		if pic, _ := readPixels(invalid); pic != nil {
			t.Fatal("accepted invalid window data")
		}
	}
	pixels := []byte{45, 67, 89, 255, 255, 0, 0, 255}
	got, actual := readPixels(frame(2, 1, 1, pixels))
	if got == nil || !actual || got.Rect.Size() != image.Pt(2, 1) || !bytes.Equal(got.Pix, pixels) {
		t.Fatal("pipe altered the source pixels or zoom level")
	}
}

func TestNeverLaunchOverRemoteSession(t *testing.T) {
	t.Setenv("DISPLAY", ":0")
	for _, name := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "MOSH_CONNECTION"} {
		t.Setenv(name, "remote")
		if Local() {
			t.Fatalf("tried to open a remote desktop for %s", name)
		}
		t.Setenv(name, "")
	}
}

func TestOriginalPixelsRemainExactAfterPan(t *testing.T) {
	src := image.NewRGBA(image.Rect(0, 0, 41, 23))
	for y := range 23 {
		for x := range 41 {
			src.SetRGBA(x, y, color.RGBA{byte(x * 5), byte(y * 7), 127, 255})
		}
	}
	v := view{image: src, frame: image.Pt(13, 9)}
	v.zoom(true)
	check := func(start image.Point) {
		t.Helper()
		dst := image.NewRGBA(image.Rectangle{Max: v.frame})
		v.paint(dst)
		if v.start != start {
			t.Fatalf("start %v, want %v", v.start, start)
		}
		for y := range v.frame.Y {
			for x := range v.frame.X {
				if dst.RGBAAt(x, y) != src.RGBAAt(x+start.X, y+start.Y) {
					t.Fatalf("resampled pixel %d,%d", x, y)
				}
			}
		}
	}
	check(image.Pt(14, 7))
	v.pan(1000, -1000)
	check(image.Pt(28, 0))
	v.pan(-1000, 1000)
	check(image.Pt(0, 14))
	v.zoom(false)
	v.frame = image.Pt(51, 33)
	dst := image.NewRGBA(image.Rectangle{Max: v.frame})
	v.paint(dst)
	if dst.RGBAAt(5, 5) != src.RGBAAt(0, 0) || dst.RGBAAt(45, 27) != src.RGBAAt(40, 22) {
		t.Fatal("stretched a small image above 100%")
	}
}

func benchSourceRGBA(w, h int) *image.RGBA {
	src := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := range h {
		row := src.Pix[y*src.Stride:]
		for x := range w {
			o := x * 4
			row[o] = byte((x*7 + y*3) & 255)
			row[o+1] = byte((x*5 + y*11) & 255)
			row[o+2] = byte((x*13 + y*2) & 255)
			row[o+3] = 255
		}
	}
	return src
}

func BenchmarkPhotoWindowPaintFit(b *testing.B) {
	v := view{image: benchSourceRGBA(1536, 1024), frame: image.Pt(900, 640)}
	dst := image.NewRGBA(image.Rectangle{Max: v.frame})
	b.ReportAllocs()
	for b.Loop() {
		v.paint(dst)
	}
}

func BenchmarkPhotoWindowPaintActual(b *testing.B) {
	v := view{image: benchSourceRGBA(1536, 1024), frame: image.Pt(900, 640)}
	v.zoom(true)
	dst := image.NewRGBA(image.Rectangle{Max: v.frame})
	b.ReportAllocs()
	for b.Loop() {
		v.paint(dst)
	}
}
