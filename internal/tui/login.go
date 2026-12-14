package tui

import (
	"fmt"
	"strings"

	"github.com/gdamore/tcell/v2"
)

func (a *app) drawLogin() {
	p, st := a.p, a.status
	w, h := p.width, p.height
	if size := len(a.qr); size > 0 && !st.Linked {
		rows := (size + 1) / 2
		if w < size || h < rows {
			p.center(h/2-2, "Vincular dispositivo", p.accent)
			p.center(h/2, fmt.Sprintf("El QR necesita %d × %d", size, rows), p.bold)
			p.center(h/2+1, "Amplía la ventana o reduce el zoom.", p.muted)
			p.center(h/2+2, fmt.Sprintf("Ahora hay %d columnas y %d filas.", w, h), p.muted)
			p.hints(h-1, "^C Salir", "^P Ocultar")
			return
		}
		x, y := (w-size)/2, (h-rows)/2
		switch {
		case w >= size+41:
			x = (w - size - 41) / 2
			left, top := x+size+4, h/2-4
			p.put(left, top, 36, "Vincula WhatsCLI", p.accent)
			for i, line := range []string{
				"1  Abre WhatsApp en tu móvil.",
				"2  En Dispositivos vinculados,",
				"   elige Vincular un dispositivo.",
				"3  Escanea este código.",
				"", "Mantén el código en privado.",
				"Ctrl+P oculta la pantalla.",
				"Ctrl+C para salir.",
			} {
				p.put(left, top+2+i, 36, line, p.text)
			}
		case h >= rows+4:
			p.center(y-2, "WhatsApp  ›  Dispositivos vinculados  ›  Vincular", p.accent)
			p.center(y+rows+1, "No compartas el código. Ctrl+P oculta la pantalla.", p.muted)
		case h > rows:
			y = h - rows
			p.center(y-1, "WhatsApp  ›  Dispositivos vinculados  ›  Vincular", p.accent)
		}
		// Half blocks preserve the quiet zone and use two square QR modules
		// per terminal cell. Never crop, serialize, log or save the payload.
		ink := tcell.StyleDefault.Foreground(tcell.NewHexColor(0x000000)).Background(tcell.NewHexColor(0xffffff))
		for row := 0; row < size; row += 2 {
			for col, dark := range a.qr[row] {
				lower := row+1 < size && a.qr[row+1][col]
				glyph := " "
				if dark && lower {
					glyph = "█"
				} else if dark {
					glyph = "▀"
				} else if lower {
					glyph = "▄"
				}
				p.put(x+col, y+row/2, 1, glyph, ink)
			}
		}
		return
	}

	title, hint := "Conectando con WhatsApp…", "El código de vinculación aparecerá aquí."
	switch {
	case st.Online && st.Linked:
		title = "Dispositivo vinculado"
		hint = "Sincronizando los chats. Puedes esperar o pulsar Intro para salir."
		if st.Synced {
			hint = "Terminando la sincronización. Intro para salir."
		}
	case st.State == "logged_out" || st.State == "error":
		title = "No se pudo mantener la sesión"
		hint = "Sal con Ctrl+C y vuelve a abrir WhatsCLI."
	case st.QR != "":
		title = "No se ha podido generar el QR"
		hint = "Espera a que se renueve o vuelve a abrir WhatsCLI."
	case st.Linked:
		hint = "Recuperando tu sesión."
	}
	p.center(h/2-3, "WhatsCLI", p.accent)
	p.center(h/2-1, title, p.bold)
	for i, l := range wrap(hint, max(2, w-4)) {
		p.center(h/2+1+i, strings.TrimSpace(l.text), p.muted)
	}
	if st.Detail != "" && !st.Online {
		for i, l := range wrap(plain(st.Detail, false), max(2, w-4)) {
			p.center(h/2+4+i, strings.TrimSpace(l.text), p.warning)
		}
	}
	p.hints(h-1, "^C Salir", "^P Ocultar")
}
