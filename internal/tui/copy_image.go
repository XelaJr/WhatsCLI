package tui

import (
	"context"
	"errors"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/clipboard"
	"github.com/XelaJr/WhatsCLI/internal/model"
)

type imageWriter interface {
	WriteImage(context.Context, []byte) error
}

// A text range in a caption always wins over a whole-message selection.
// Copying the full image is explicit and requires the same opt-in as F4.
func (a *app) copySelectedImage() bool {
	h, c := &a.history, &a.clip
	if !a.display.ShowMedia || !a.active() || !a.interactive() || a.layout.tooSmall {
		return false
	}
	id := h.zoom
	if id == "" && a.focus == selectReply && !h.selection.active() {
		id = h.reply
	}
	if id == "" {
		return false
	}
	var m model.Message
	for _, item := range h.items {
		if item.ID == id {
			m = item
			break
		}
	}
	if m.Kind != "image" && m.Kind != "sticker" {
		return h.zoom != "" // an invalidated viewer must never turn Copy into Quit
	}
	if c.written != nil {
		a.notify("Hay una copia en curso.")
		return true
	}

	a.localImage = nil
	source := a.previews.source
	entry := h.previews[id]
	if source == nil || m.ChatID != a.selected.ID || m.MediaMissing ||
		(m.ExpiresAt > 0 && m.ExpiresAt <= time.Now().Unix()) ||
		(h.zoom != "" && (!entry.ready() || !sameImage(entry.message, m))) {
		a.notify("La imagen ya no está disponible.")
		return true
	}

	// Capture immutable full pixels or full attachment bytes on the event
	// loop. Never export the reduced preview, a crop or a terminal screenshot.
	var full *terminalImage
	var file []byte
	if h.zoom != "" {
		full = h.detail.full
	}
	if entry != nil && sameImage(entry.message, m) {
		file = entry.file
	}
	if full == nil && len(file) == 0 {
		a.clipNotice("Descargando imagen para copiar…")
	} else {
		a.clipNotice("Copiando imagen…")
	}
	c.copyTarget = &m
	a.imageCopyWorker(12*time.Second, func(ctx context.Context) ([]byte, error) {
		if full == nil {
			if len(file) == 0 {
				data, err := source.LoadImage(ctx, m, model.FullSize)
				if err != nil {
					return nil, err
				}
				if data.Size != model.FullSize {
					return nil, model.ErrNotFound
				}
				file = data.Bytes
			}
			full = nativeImage(ctx, decodeImage(ctx, file), true)
		}
		png := clipboardPNG(ctx, full)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if len(png) == 0 {
			return nil, model.ErrInvalid
		}
		if len(png) > maxClipboardImageBytes {
			return nil, clipboard.ErrTooLarge
		}
		// A lock or revocation can reach the index before the next UI
		// snapshot, including while encoding an already-open photograph.
		if checker, ok := source.(interface {
			CheckImage(context.Context, model.Message) error
		}); ok {
			if err := checker.CheckImage(ctx, m); err != nil {
				return nil, err
			}
		}
		return png, nil
	})
	return true
}

// All four viewer representations contain only locally decoded pixels.
// Reuse the same cancellable PNG encoder and preserve sticker transparency.
func clipboardPNG(ctx context.Context, pic *terminalImage) []byte {
	switch {
	case pic == nil || ctx.Err() != nil:
		return nil
	case pic.pixels != nil:
		if rgbaOpaque(pic.pixels) {
			return fastEncodePNGRGBAOpaque(ctx, pic.pixels)
		}
		return fastEncodePNGRGBAPremul(ctx, pic.pixels)
	case pic.rgb:
		return fastEncodePNGRGB24(ctx, pic.size.X, pic.size.Y, pic.data)
	case pic.rgba:
		return fastEncodePNGNRGBA(ctx, pic.size.X, pic.size.Y, pic.data, pic.size.X*4)
	default:
		return pic.data // PNG encoded locally by encodeTerminalImage
	}
}

func (a *app) imageCopyWorker(timeout time.Duration, work func(context.Context) ([]byte, error)) {
	deadline := time.Now().Add(timeout)
	if t := a.clip.copyTarget.ExpiresAt; t > 0 && time.Unix(t, 0).Before(deadline) {
		deadline = time.Unix(t, 0)
	}
	ctx, cancel := context.WithDeadline(a.ctx, deadline)
	done := make(chan clipboardResult, 1)
	a.clip.written, a.clip.stopCopy = done, cancel
	a.wg.Go(func() {
		defer cancel()
		png, err := work(ctx)
		done <- clipboardResult{imageCopy: true, png: png, err: err}
	})
}

// Esc may return to the composer and queue a paste while the copy finishes.
// Its original message must still be present, unchanged and accessible.
func (a *app) checkImageCopy() {
	m := a.clip.copyTarget
	if m == nil {
		return
	}
	if a.active() && a.interactive() && a.display.ShowMedia && !a.layout.tooSmall &&
		a.selected.ID == m.ChatID && (m.ExpiresAt == 0 || m.ExpiresAt > time.Now().Unix()) {
		for _, current := range a.history.items {
			if current.ID == m.ID && sameImage(current, *m) {
				return
			}
		}
	}
	a.cancelImageCopy()
}

func (a *app) cancelImageCopy() {
	c := &a.clip
	if c.stopCopy == nil {
		return
	}
	c.stopCopy()
	c.copyTarget, c.stopCopy = nil, nil
	c.stopRead()
}

// Revalidate on the UI goroutine between encoding and handing any bytes to
// the desktop. Keep the write slot occupied until both stages have settled.
func (a *app) finishImageCopy(r clipboardResult) bool {
	c := &a.clip
	a.checkImageCopy()
	if c.copyTarget == nil {
		c.written = nil
		c.stopRead()
		return true
	}
	if len(r.png) > 0 && (r.err == nil || errors.Is(r.err, clipboard.ErrUnavailable)) {
		if desktop, ok := c.desktop.(imageWriter); ok && r.err == nil {
			a.imageCopyWorker(5*time.Second, func(ctx context.Context) ([]byte, error) {
				err := desktop.WriteImage(ctx, r.png)
				if errors.Is(err, clipboard.ErrUnavailable) {
					return r.png, err
				}
				return nil, err
			})
			return true
		}

		// OSC 52 transports text only. Keep the image inside this session
		// and reserve the explicit image-paste shortcut for this fallback.
		c.written, c.copyTarget, c.stopCopy = nil, nil, nil
		a.localImage = r.png
		a.clipNotice("F5 para pegar en WhatsCLI")
		if c.target != nil && c.imageOnly {
			a.readClipboard()
		} else {
			c.stopRead()
		}
		return true
	}
	c.copyTarget, c.stopCopy = nil, nil
	if errors.Is(r.err, model.ErrLocked) || errors.Is(r.err, model.ErrForbidden) || errors.Is(r.err, model.ErrUnlinked) {
		a.generation++
		a.apply(snapshot{generation: a.generation, status: a.status, fields: messages, query: a.messageQuery(), pageErr: r.err})
	}
	return false
}
