package clipboard

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"image/color"
	"os"
	"testing"
	"time"

	"golang.org/x/image/bmp"
)

func TestBitmapFile(t *testing.T) {
	le := binary.LittleEndian
	for _, header := range []int{40, 52, 108, 124} {
		data := make([]byte, bmpHeader+header+4)
		dib := data[bmpHeader:]
		le.PutUint32(dib, uint32(header))
		le.PutUint32(dib[4:], 1)
		le.PutUint32(dib[8:], 1)
		le.PutUint16(dib[12:], 1)
		le.PutUint16(dib[14:], 32)
		if header == 52 {
			le.PutUint32(dib, 40)
			le.PutUint32(dib[16:], 3)
			le.PutUint32(dib[40:], 0xff0000)
			le.PutUint32(dib[44:], 0xff00)
			le.PutUint32(dib[48:], 0xff)
		}
		copy(dib[header:], []byte{1, 2, 3, 255})
		if _, err := bitmapFile(bytes.Clone(data[:bmpHeader+header])); err == nil {
			t.Fatal("accepted a DIB without pixels")
		}
		file, err := bitmapFile(data)
		if err != nil {
			t.Fatal(err)
		}
		got, err := bmp.Decode(bytes.NewReader(file))
		if err != nil || color.RGBAModel.Convert(got.At(0, 0)) != (color.RGBA{3, 2, 1, 255}) {
			t.Fatalf("header %d: %v", header, err)
		}
	}
}

// Exercise the native screenshot path in isolation from the PNG format.
func TestDesktopDIB(t *testing.T) {
	if os.Getenv("WHATSCLI_TEST_DISPOSABLE_CLIPBOARD") != "1" || !Local() {
		t.Skip("requires a disposable desktop")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := System{}
	if err := c.WriteImage(ctx, clipboardPNG(t)); err != nil {
		t.Fatal(err)
	}
	err := withClipboard(ctx, false, func() error {
		for _, id := range []uintptr{pngFormat(), cfDIB} {
			h, _, _ := getClipboardData.Call(id)
			if h == 0 {
				return ErrNoImage
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	dib := make([]byte, 44)
	le := binary.LittleEndian
	le.PutUint32(dib, 40)
	le.PutUint32(dib[4:], 1)
	le.PutUint32(dib[8:], 1)
	le.PutUint16(dib[12:], 1)
	le.PutUint16(dib[14:], 24)
	copy(dib[40:], []byte{7, 6, 5})
	if err := publish(ctx, clipFormat{cfDIB, dib}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadImage(ctx, 40); !errors.Is(err, ErrTooLarge) {
		t.Fatal(err)
	}
	data, err := c.ReadImage(ctx, 2048)
	if err != nil {
		t.Fatal(err)
	}
	img, err := bmp.Decode(bytes.NewReader(data))
	if err != nil || color.RGBAModel.Convert(img.At(0, 0)) != (color.RGBA{5, 6, 7, 255}) {
		t.Fatalf("DIB pixels failed: %v", err)
	}
}
