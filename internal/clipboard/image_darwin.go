package clipboard

/*
#cgo LDFLAGS: -framework AppKit -framework ImageIO -framework CoreGraphics -framework CoreFoundation -framework Foundation
#include <stdlib.h>

int wcReadImage(void **out, int limit, int maxPixels);
int wcWriteImage(const void *png, size_t length);
*/
import "C"

import (
	"context"
	"math"
	"unsafe"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func (System) ReadImage(ctx context.Context, limit int) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	var out unsafe.Pointer
	n := C.wcReadImage(&out, C.int(min(max(0, limit), math.MaxInt32)), model.MaxImagePixels)
	switch n {
	case 0:
		return nil, ErrNoImage
	case -1:
		return nil, ErrTooLarge
	case -2:
		return nil, ErrUnavailable
	}
	defer C.free(out)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return C.GoBytes(out, n), nil
}

func (System) WriteImage(ctx context.Context, png []byte) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(png) == 0 {
		return ErrNoImage
	}
	if C.wcWriteImage(unsafe.Pointer(&png[0]), C.size_t(len(png))) == 0 {
		return ErrUnavailable
	}
	return nil
}
