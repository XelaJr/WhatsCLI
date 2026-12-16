package tui

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/draw"
	"image/jpeg"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
)

// Keep attachments separate from editable text. A literal "[image]" is
// always just text, and a clipboard path never authorizes reading a file.
type draftPhoto struct {
	jpeg  []byte
	thumb preview
}

type draftPhotos [4]*draftPhoto

const maxDraftPhotoBytes = 32 << 20

func (photo *draftPhoto) bytes() int {
	return cap(photo.jpeg) + cap(photo.thumb.image.Pix) + cap(photo.thumb.native.data)
}

func (photos draftPhotos) count() int {
	for i, photo := range photos {
		if photo == nil {
			return i
		}
	}
	return len(photos)
}

func (photos *draftPhotos) remove(i int) {
	copy(photos[i:], photos[i+1:])
	photos[len(photos)-1] = nil
}

func (photos draftPhotos) bytes() int {
	n := 0
	for _, photo := range photos {
		if photo == nil {
			break
		}
		n += photo.bytes()
	}
	return n
}

func (a *app) draftImageBytes() int {
	n := 0
	for _, d := range a.drafts {
		n += d.photos.bytes() + d.pendingBytes
		for i := range d.unsent {
			n += d.unsent[i].photos.bytes()
		}
	}
	return n
}

type imageReader interface {
	ReadImage(context.Context, int) ([]byte, error)
}

// Only Ctrl+V in the composer probes for an image before reading text.
// F5 never falls back to text, including when a terminal owns Ctrl+V.
func readPhoto(ctx context.Context, desktop desktopClipboard, data []byte, only, kitty bool) clipboardResult {
	var err error
	if data == nil {
		if reader, ok := desktop.(imageReader); ok {
			data, err = reader.ReadImage(ctx, maxClipboardImageBytes)
		} else {
			err = clipboard.ErrUnavailable
		}
		if !only && (errors.Is(err, clipboard.ErrNoImage) || errors.Is(err, clipboard.ErrUnavailable)) {
			return clipboardResult{}
		}
	}
	r := clipboardResult{imagePaste: true, err: err}
	if err == nil {
		r.photo, r.err = preparePhoto(ctx, data, kitty)
	}
	if ctx.Err() != nil {
		r.err = ctx.Err()
	}
	return r
}

// Decode once off the input loop. Only re-encoded pixels (no EXIF, location,
// comments or trailing clipboard data) may become a WhatsApp photo.
func preparePhoto(ctx context.Context, data []byte, kitty bool) (*draftPhoto, error) {
	if len(data) > maxClipboardImageBytes {
		return nil, clipboard.ErrTooLarge
	}
	src := decodeBoundedImage(ctx, data, maxClipboardImageBytes)
	if src == nil {
		return nil, model.ErrInvalid
	}
	size := src.Bounds().Size()
	if max(size.X, size.Y) > model.MaxSendImageSide {
		scaled, _ := scaleThumbnail(ctx, src, image.Pt(model.MaxSendImageSide, model.MaxSendImageSide))
		if scaled == nil {
			return nil, model.ErrInvalid
		}
		src = scaled
	}
	// JPEG has no alpha. Composite against white before making either
	// the preview or the upload, including fully transparent pixels.
	if s, ok := src.(interface{ Opaque() bool }); !ok || !s.Opaque() {
		flat := image.NewRGBA(src.Bounds())
		draw.Draw(flat, flat.Rect, image.White, image.Point{}, draw.Src)
		draw.Draw(flat, flat.Rect, src, flat.Rect.Min, draw.Over)
		src = flat
	}
	out := &imageBuffer{ctx: ctx}
	for _, quality := range [...]int{92, 82, 70} {
		out.Reset()
		if err := jpeg.Encode(out, src, &jpeg.Options{Quality: quality}); err != nil {
			return nil, err
		}
		if out.Len() <= model.MaxImageBytes {
			break
		}
	}
	if out.Len() > model.MaxImageBytes {
		return nil, clipboard.ErrTooLarge
	}
	mini, _ := scaleThumbnail(ctx, src, image.Pt(384, 240))
	if mini == nil {
		return nil, model.ErrInvalid
	}
	native := nativeImageHint(ctx, mini, kitty, true)
	if native == nil {
		return nil, model.ErrInvalid
	}
	// Avoid retaining the larger buffer of an earlier encoding attempt.
	payload := out.Bytes()
	if cap(payload) > model.MaxImageBytes {
		payload = bytes.Clone(payload)
	}
	return &draftPhoto{jpeg: payload, thumb: preview{image: mini, native: native}}, nil
}

func (a *app) attachPhoto(r clipboardResult) bool {
	_, supported := a.api.(model.ImageSender)
	switch {
	case errors.Is(r.err, clipboard.ErrNoImage):
		a.notify("No hay una imagen en el portapapeles.")
	case errors.Is(r.err, clipboard.ErrUnavailable):
		a.notify("Sin portapapeles gráfico. Copia una foto del chat y pulsa F5.")
	case errors.Is(r.err, clipboard.ErrTooLarge):
		a.notify("Imagen demasiado grande. Prueba con una más pequeña.")
	case errors.Is(r.err, context.DeadlineExceeded):
		a.notify("Se agotó el tiempo de pegado. Vuelve a intentarlo.")
	case r.err != nil || r.photo == nil:
		a.notify("Imagen no compatible. Usa PNG, JPEG o WebP de hasta 12 Mpx.")
	case !supported:
		a.notify("Pega fotos en la ventana que comparte la sesión.")
	case a.draft().photos.count() == len(draftPhotos{}):
		a.notify("Máximo de 4 fotos por borrador.")
	case a.draftImageBytes()+r.photo.bytes() > maxDraftPhotoBytes:
		a.notify("Límite de fotos en memoria (32 MiB). Envía o quita alguna.")
	default:
		d := a.draft()
		a.clearSelection()
		n := d.photos.count()
		d.photos[n] = r.photo
		// The retry key belongs to the first message. Editing only
		// subsequent attachments must not resubmit an unconfirmed one.
		if n == 0 {
			a.edited()
		}
		a.notice, a.noticeUntil = "", nil
		return true
	}
	return false
}

// Keep the labels visible even in a 32x11 window with a multi-line
// caption and a reply. The preview borrows at most a quarter of the grid.
func (a *app) drawDraftPhotos(photos draftPhotos, bottom int) int {
	p, l := a.p, &a.layout
	n := photos.count()
	width := l.mainWidth - 2
	slot := min(34, width/n)
	height := 0
	if a.display.ShowMedia {
		height = max(0, min(8, p.height/4, bottom-4))
	}
	l.media = true
	for i, photo := range photos[:n] {
		x := l.mainX + 1 + i*slot
		label := x
		if height > 0 {
			entry := &photo.thumb
			t := &entry.tile
			cols := slot - 1
			if p.graphics == nil {
				t.resize(entry, cols, height, p.monochrome)
			} else {
				cell := p.graphics.cellSize()
				if cell == (image.Point{}) {
					cell = image.Pt(10, 20)
				}
				entry.inlineRows(cols, height, p.monochrome, cell)
			}
			left := x + (slot-t.cols)/2
			for row := range t.rows {
				y := bottom - t.rows + row
				if p.graphics != nil {
					p.graphics.row(entry.native, left, y, t.cols, t.rows, row).ephemeral = true
				} else {
					p.imageRow(left, y, entry, t, row)
				}
			}
			label += (slot - 7) / 2
		} else {
			label = l.mainX + 1 + i*min(9, slot)
		}
		p.put(label, bottom, 7, "[image]", p.accent)
	}
	return bottom - height - 1
}

func (a *app) removeLastPhoto() {
	if d := a.drafts[a.selected.ID]; d != nil && d.photos[0] != nil {
		d.photos.remove(d.photos.count() - 1)
		if d.photos[0] == nil {
			a.edited()
		}
	}
}
