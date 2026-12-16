package tui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"os/exec"
	"strings"
	"testing"
	"time"
	"unicode"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
)

func TestFirstFrameWaitsForSessionStatus(t *testing.T) {
	s := simulation(t, 96, 26)
	a := newApp(s, demoAPI(t), Options{})
	a.ctx = t.Context()
	t.Cleanup(a.wg.Wait)
	a.draw()
	if frame := painted(s); !strings.Contains(frame, "Cargando") || strings.Contains(frame, "WhatsApp") || strings.Contains(frame, "vinculación") {
		t.Fatal("announced a connection before receiving the session status")
	}
	refresh(t, a)
	if frame := painted(s); !strings.Contains(frame, "Demo") || strings.Contains(frame, "Cargando") {
		t.Fatal("demo did not replace the initial frame")
	}
}

func TestQRPreservesQuietZoneAndIsScannable(t *testing.T) {
	s := simulation(t, 80, 24)
	a := newApp(s, nil, Options{LoginOnly: true})
	const prefix = "https://example.invalid/"
	code := prefix + strings.Repeat("x", 250-len(prefix))
	a.apply(snapshot{status: model.Status{State: "pairing", QR: code}})
	a.draw()
	size := len(a.qr)
	rows := (size + 1) / 2
	if size == 0 || rows <= 24 {
		t.Fatalf("unexpected QR width %d", size)
	}
	small := painted(s)
	if !strings.Contains(small, fmt.Sprintf("%d × %d", size, rows)) || strings.ContainsAny(small, "▀▄█") || strings.Contains(small, prefix) {
		t.Fatalf("small terminal exposes a partial code: %q", small)
	}
	// Reconstruct from the actual terminal cells, not the input bitmap.
	// Use a clean synthetic payload and keep all data in memory.
	s.SetSize(size, rows)
	a.draw()
	const scale = 6
	raster := image.NewGray(image.Rect(0, 0, size*scale, size*scale))
	for y := range size {
		for x := range size {
			g, _, _ := s.Get(x, y/2)
			dark := g == "█" || (y%2 == 0 && g == "▀") || (y%2 == 1 && g == "▄")
			if dark != a.qr[y][x] {
				t.Fatalf("QR pixel at (%d,%d) corrupted", x, y)
			}
			if !dark {
				for dy := range scale {
					for dx := range scale {
						raster.SetGray(x*scale+dx, y*scale+dy, color.Gray{Y: 255})
					}
				}
			}
		}
	}
	s.SetSize(size+50, rows+4)
	a.draw()
	if !strings.Contains(painted(s), "WhatsApp") || strings.Contains(painted(s), code) {
		t.Fatal("bad QR instructions")
	}
	a.apply(snapshot{status: model.Status{State: "error", Detail: "El QR ha caducado."}})
	a.draw()
	if strings.ContainsAny(painted(s), "▀▄█") || len(a.qr) != 0 || !errors.Is(a.onExit(), model.ErrUnlinked) {
		t.Fatal("expired QR left on screen")
	}
	if command, err := exec.LookPath("zbarimg"); err == nil {
		var buf bytes.Buffer
		if err := png.Encode(&buf, raster); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, command, "--quiet", "--raw", "-")
		cmd.Stdin = &buf
		out, err := cmd.Output()
		if err != nil || strings.TrimSpace(string(out)) != code {
			t.Fatalf("independent decoder could not scan synthetic QR (%v)", err)
		}
		t.Logf("zbar decoded the %d × %d cell QR", size, rows)
	}
}

func TestLoginLifecycle(t *testing.T) {
	s := simulation(t, 96, 26)
	a := newApp(s, nil, Options{LoginOnly: true})
	if !errors.Is(a.onExit(), context.Canceled) {
		t.Fatal("unlinked exit should cancel")
	}
	a.apply(snapshot{status: model.Status{State: "online", Linked: true, Online: true}})
	a.draw()
	if a.loginTimeout == nil || a.loginDone != nil || !strings.Contains(painted(s), "Sincronizando") || a.onExit() != nil {
		t.Fatal("did not wait for history sync")
	}
	a.apply(snapshot{status: model.Status{State: "online", Linked: true, Online: true, Synced: true}})
	if a.loginDone == nil {
		t.Fatal("missing sync grace period")
	}
	a.apply(snapshot{status: model.Status{State: "disconnected", Linked: true}})
	if a.loginDone != nil || a.loginTimeout != nil {
		t.Fatal("login could finish while offline")
	}
}

func TestResizeAndCompactMode(t *testing.T) {
	a, s, _ := fixture(t, 60, 17)
	if a.layout.sidebar != 60 || strings.Contains(painted(s), "+1202") {
		t.Fatal("expected compact list")
	}
	press(a, tcell.KeyEnter)
	typeText(a, "línea 1")
	press(a, tcell.KeyCtrlJ)
	typeText(a, "línea 2 👋")
	a.draw()
	if a.layout.sidebar != 0 || !strings.Contains(painted(s), "+1202") {
		t.Fatal("expected compact chat")
	}
	for _, dims := range [][2]int{{0, 0}, {1, 1}, {5, 3}, {31, 10}, {32, 11}, {45, 14}, {73, 24}, {74, 23}, {80, 24}, {112, 39}, {230, 55}} {
		w, h := dims[0], dims[1]
		s.SetSize(w, h)
		a.event(tcell.NewEventResize(w, h))
		a.draw()
		x, y, ok := s.GetCursor()
		if a.layout.tooSmall {
			if ok || strings.Contains(painted(s), "línea 1") {
				t.Fatal("small terminal leaked a draft")
			}
			continue
		}
		if !ok || x < 0 || y < 0 || x >= w || y >= h {
			t.Fatalf("cursor outside %dx%d at %d,%d", w, h, x, y)
		}
		if !strings.Contains(painted(s), "línea 2 👋") {
			t.Fatalf("missing draft at %dx%d", w, h)
		}
	}
}

func TestMaliciousTerminalContentAndExpiry(t *testing.T) {
	t.Setenv("NO_COLOR", "1")
	a, s, _ := fixture(t, 105, 24)
	a.selected.Name = "Nombre\x1b]52;c;Zg==\x07\n\u202e"
	a.chats[0].items[0] = a.selected
	a.history.set(model.Messages{Items: []model.Message{
		{ID: "a", Text: "No debe aparecer", ExpiresAt: time.Now().Unix() - 1},
		{ID: "b", Text: "Tampoco debe aparecer", Kind: "deleted"},
		{ID: "c", Text: "\x1b[31mENTRADA\u009b0m\x1b[2J\a\u202e\u2069\nsegunda línea\t👩‍💻", Edited: true},
	}})
	a.draw()
	view := painted(s)
	if strings.Contains(view, "debe aparecer") || !strings.Contains(view, "Mensaje eliminado") || !strings.Contains(view, "segunda línea 👩‍💻") {
		t.Fatalf("unexpected history: %q", view)
	}
	for _, r := range view {
		if unicode.Is(unicode.Bidi_Control, r) || (unicode.IsControl(r) && r != '\n') {
			t.Fatalf("unsafe control U+%04X in rendered output", r)
		}
	}
	if s.GetTitle() != "" || len(s.GetClipboardData()) > 0 {
		t.Fatal("modified terminal state")
	}
	press(a, tcell.KeyCtrlR)
	a.draw()
	if a.history.reply != "c" {
		t.Fatal("reply should highlight latest visible message")
	}
	press(a, tcell.KeyUp)
	if a.history.reply != "c" {
		t.Fatal("selected a deleted or expired message")
	}
	press(a, tcell.KeyEsc)
	a.apply(snapshot{status: a.status, query: a.messageQuery(), fields: messages, pageErr: model.ErrLocked})
	a.draw()
	if strings.Contains(painted(s), "ENTRADA") || a.selected.ID != "" {
		t.Fatal("locked data left visible")
	}
}

type metered struct {
	tcell.Screen
	put    int
	frames int
}

func (s *metered) Show() {
	s.frames++
	s.Screen.Show()
}

func (s *metered) Put(x, y int, g string, style tcell.Style) (string, int) {
	s.put++
	return s.Screen.Put(x, y, g, style)
}

func TestIncrementalDraw(t *testing.T) {
	a, s, _ := fixture(t, 120, 40)
	m := &metered{Screen: s}
	a.p.screen = m
	press(a, tcell.KeyEnter)
	typeText(a, "prueba")
	a.draw()
	m.put, m.frames = 0, 0
	a.draw()
	if m.put != 0 || m.frames != 0 {
		t.Fatalf("unchanged frame wrote %d cells and %d frames", m.put, m.frames)
	}
	typeText(a, "s")
	a.draw()
	if m.put > 2 {
		t.Fatalf("one keystroke repainted %d cells", m.put)
	}
}

func TestComposerRedrawPreservesSidebarAndGraphemes(t *testing.T) {
	a, s, f := fixture(t, 104, 16)
	press(a, tcell.KeyEnter)
	typeText(a, "h")
	a.draw()

	// Change the sidebar beside the draft and draw a multi-rune grapheme
	// in the header before the next keystroke.
	for i := range f.Batch.Chats {
		c := &f.Batch.Chats[i]
		if c.ID == a.selected.ID {
			c.Name = "Clara ❤️"
		} else if c.Group {
			c.Name = "Nuevo grupo"
		}
	}
	a.want = all
	refresh(t, a)
	row := func() string { return strings.Split(painted(s), "\n")[a.layout.inputY] }
	if !strings.Contains(row(), "Nuevo grupo") || !strings.Contains(painted(s), "Clara ❤️") {
		t.Fatal("expected a renamed group beside the draft and an emoji in the header")
	}

	typeText(a, "i")
	a.draw()
	if line := row(); !strings.Contains(line, "Nuevo grupo") || !strings.Contains(line, "› hi") {
		t.Fatalf("partial redraw restored an old frame: %q", line)
	}
	a.notify("aviso")
	a.draw() // A full redraw must still be able to look up the header cluster.
	if !strings.Contains(painted(s), "Clara ❤️") {
		t.Fatal("lost the emoji after editing the draft")
	}
}

func BenchmarkTypingFrame(b *testing.B) {
	a, _, _ := fixture(b, 120, 40)
	press(a, tcell.KeyEnter)
	typeText(a, "Escribiendo una frase")
	a.draw()
	b.ReportAllocs()
	add := true
	for b.Loop() {
		if add {
			typeText(a, "s")
		} else {
			press(a, tcell.KeyBackspace2)
		}
		add = !add
		a.draw()
	}
}

func BenchmarkWrapHistoryPage(b *testing.B) {
	items := make([]model.Message, 100)
	for i := range items {
		items[i] = model.Message{ID: fmt.Sprint(i), Timestamp: 1770000123, Text: strings.Repeat("Línea con acentos y emoji 🌍 ", 3)}
	}
	b.ReportAllocs()
	now := time.Now()
	for b.Loop() {
		h := timeline{items: items}
		h.prepare(65, 32, now)
	}
}

// An adversarial but valid page can contain more than 1.6 million lines.
// Benchmark the full page so memory regressions are visible as well as time.
func BenchmarkFragmentedHistoryPage(b *testing.B) {
	body := strings.Repeat("\n", model.MaxTextBytes)
	items := make([]model.Message, 100)
	for i := range items {
		items[i] = model.Message{ID: fmt.Sprint(i), Timestamp: 1770000123, Text: body}
	}
	now := time.Now()
	b.ReportAllocs()
	for b.Loop() {
		h := timeline{items: items}
		h.prepare(65, 32, now)
		if len(h.rows) != len(items)*(len(body)+1)+1 {
			b.Fatal("dropped rows")
		}
	}
}
