package clipboard

import (
	"bytes"
	"context"
	"encoding/binary"
	"image/png"
	"sync"
	"unsafe"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"golang.org/x/image/bmp"
	"golang.org/x/sys/windows"
)

const (
	cfDIB     = 8
	cfDIBV5   = 17
	bmpHeader = 14
)

var pngFormat = sync.OnceValue(func() uintptr {
	name, _ := windows.UTF16PtrFromString("PNG")
	id, _, _ := user32.NewProc("RegisterClipboardFormatW").Call(uintptr(unsafe.Pointer(name)))
	return id
})

func (System) ReadImage(ctx context.Context, limit int) ([]byte, error) {
	var data []byte
	err := withClipboard(ctx, false, func() error {
		// Prefer the registered PNG format (including transparency).
		// Windows synthesizes CF_DIB from a clipboard bitmap on demand.
		pngID := pngFormat()
		for _, id := range []uintptr{pngID, cfDIB, cfDIBV5} {
			if id == 0 {
				continue
			}
			h, _, _ := getClipboardData.Call(id)
			if h == 0 {
				continue
			}
			size, _, _ := globalSize.Call(h)
			if size == 0 {
				continue
			}
			offset := 0
			if id != pngID {
				offset = bmpHeader
			}
			if limit < offset || size > uintptr(limit-offset) {
				return ErrTooLarge
			}
			p, _, _ := globalLock.Call(h)
			if p == 0 {
				return ErrUnavailable
			}
			defer globalUnlock.Call(h)
			data = make([]byte, offset+int(size))
			moveMemory.Call(uintptr(unsafe.Pointer(&data[offset])), p, size)
			if id == pngID {
				return nil
			}
			var err error
			data, err = bitmapFile(data)
			return err
		}
		return ErrNoImage
	})
	if err != nil {
		return nil, err
	}
	return data, nil
}

// Add the file header omitted by CF_DIB. Reuse the bounded copy above,
// leaving pixel decoding and dimension checks to the common image path.
func bitmapFile(data []byte) ([]byte, error) {
	if len(data) < bmpHeader+40 {
		return nil, ErrNoImage
	}
	dib := data[bmpHeader:]
	le := binary.LittleEndian
	header := le.Uint32(dib)
	if (header != 40 && header != 108 && header != 124) || int(header) > len(dib) {
		return nil, ErrNoImage
	}
	bpp := le.Uint16(dib[14:])
	colors := le.Uint32(dib[32:])
	if colors == 0 && bpp <= 8 {
		colors = 1 << bpp
	}
	if colors > 256 {
		return nil, ErrNoImage
	}
	// Some screen capture tools append the standard BGR channel masks
	// to BITMAPINFOHEADER. Normalize this to ordinary uncompressed RGB.
	if header == 40 && le.Uint32(dib[16:]) == 3 {
		if len(dib) < 52 || le.Uint32(dib[40:]) != 0xff0000 ||
			le.Uint32(dib[44:]) != 0xff00 || le.Uint32(dib[48:]) != 0xff {
			return nil, ErrNoImage
		}
		le.PutUint32(dib[16:], 0)
		copy(dib[12:], dib[:40])
		data = data[12:]
	}
	offset := bmpHeader + header + colors*4
	if int(offset) >= len(data) {
		return nil, ErrNoImage
	}
	copy(data, "BM")
	le.PutUint32(data[2:], uint32(len(data)))
	clear(data[6:10])
	le.PutUint32(data[10:], offset)
	return data, nil
}

func (System) WriteImage(ctx context.Context, data []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return ErrNoImage
	}
	if cfg.Width > 8192 || cfg.Height > 8192 || cfg.Width*cfg.Height > model.MaxImagePixels {
		return ErrTooLarge
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		return ErrNoImage
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	// Paint and other traditional Win32 clients expect a device-independent
	// bitmap, while browsers and modern editors can use the original PNG.
	var buf bytes.Buffer
	buf.Grow(54 + cfg.Width*cfg.Height*4)
	if bmp.Encode(&buf, img) != nil {
		return ErrUnavailable
	}
	dib := clipFormat{cfDIB, buf.Bytes()[bmpHeader:]}
	if id := pngFormat(); id != 0 {
		return publish(ctx, clipFormat{id, data}, dib)
	}
	return publish(ctx, dib)
}
