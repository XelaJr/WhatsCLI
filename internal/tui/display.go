package tui

import (
	"context"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func (a *app) initDisplay() {
	store := a.opts.Display
	if store == nil || a.opts.LoginOnly {
		return
	}
	display, err := store.Display(a.ctx)
	if err != nil {
		a.notify("No se pudieron leer los ajustes. Se usan los valores de privacidad iniciales.")
		return
	}
	a.display = display
	a.saveDisplay = make(chan model.Display, 1)
	a.saveFailed = make(chan model.Display, 1)
	// Serialize changes without waiting on the database in the input loop.
	// Closing the channel drains the last selection before the profile closes.
	a.wg.Go(func() {
		for d := range a.saveDisplay {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(a.ctx), 3*time.Second)
			err := store.SaveDisplay(ctx, d)
			cancel()
			if err != nil {
				replaceDisplay(a.saveFailed, d)
			}
		}
	})
}

// Each channel has one producer and room for one complete preference pair.
// Coalesce fast changes without blocking input or shutdown.
func replaceDisplay(c chan model.Display, d model.Display) {
	select {
	case <-c:
	default:
	}
	c <- d
}

func (a *app) toggleDisplay(k tcell.Key) {
	a.helpTop = 0
	var message string
	switch k {
	case tcell.KeyF2:
		if a.previews.source == nil {
			a.notify("F2 · Abre las fotos en la ventana que comparte la sesión.")
			return
		}
		a.display.ShowMedia = !a.display.ShowMedia
		if a.display.ShowMedia {
			message = "F2 · Fotos y stickers visibles"
		} else {
			a.cancelImageCopy()
			a.localImage = nil
			a.clearPreviews()
			message = "F2 · Fotos y stickers ocultos"
		}
	case tcell.KeyF3:
		a.display.KeepVisible = !a.display.KeepVisible
		if a.display.KeepVisible {
			message = "F3 · Visible sin foco"
		} else {
			message = "F3 · Ocultar al perder el foco"
		}
	}
	if !a.help {
		a.notice, a.noticeStyle = message, a.p.accent
		a.noticeUntil = time.After(2500 * time.Millisecond)
	} else if a.noticeStyle == a.p.accent {
		a.notice, a.noticeUntil = "", nil
	}
	if a.saveDisplay != nil {
		replaceDisplay(a.saveDisplay, a.display)
	} else if a.opts.Display != nil {
		a.notify("No se pudo leer el perfil. El ajuste solo se aplica a esta ventana.")
	}
}
