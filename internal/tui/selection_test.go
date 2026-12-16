package tui

import (
	"fmt"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/model"
	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
)

func modified(a *app, mod tcell.ModMask, keys ...tcell.Key) {
	for _, key := range keys {
		a.event(tcell.NewEventKey(key, 0, mod))
	}
}

func clickDrag(a *app, x1, y1, x2, y2 int) {
	a.event(tcell.NewEventMouse(x1, y1, tcell.Button1, 0))
	a.event(tcell.NewEventMouse(x2, y2, tcell.Button1, 0))
	a.event(tcell.NewEventMouse(x2, y2, tcell.ButtonNone, 0))
}

func expectSelection(t *testing.T, a *app, want string) {
	t.Helper()
	if got := a.selectedText(); got != want || a.hasSelection() != (want != "") {
		t.Fatalf("selection %q, want %q", got, want)
	}
}

func TestSelectGraphemesAndEdit(t *testing.T) {
	a, s, _ := fixture(t, 94, 24)
	press(a, tcell.KeyEnter)
	const emoji = "👩🏽‍💻🇪🇸"
	a.insert("uno e\u0301" + emoji + "界")
	press(a, tcell.KeyLeft)
	modified(a, tcell.ModShift, tcell.KeyLeft, tcell.KeyLeft)
	expectSelection(t, a, emoji)
	a.draw()
	x := a.layout.mainX + 3
	y := a.layout.inputY
	for _, offset := range []int{4, 5, 7, 9} {
		_, style, _ := s.Get(x+offset, y)
		if (style == a.p.styles[styleHighlight]) != (offset == 5 || offset == 7) {
			t.Fatalf("highlight at %d doesn't cover exactly the selected glyphs", offset)
		}
	}
	modified(a, tcell.ModShift, tcell.KeyLeft)
	expectSelection(t, a, "e\u0301"+emoji)
	press(a, tcell.KeyLeft)
	if a.draft().pos != 4 || a.hasSelection() {
		t.Fatal("left did not collapse to the lower boundary")
	}
	modified(a, tcell.ModShift, tcell.KeyEnd)
	expectSelection(t, a, "e\u0301"+emoji+"界")
	typeText(a, "dos")
	if a.draft().value != "uno dos" || a.hasSelection() {
		t.Fatal("typing did not replace selection")
	}
	modified(a, tcell.ModShift|tcell.ModCtrl, tcell.KeyLeft)
	expectSelection(t, a, "dos")
	press(a, tcell.KeyBackspace)
	if a.draft().value != "uno " || a.draft().pos != 4 {
		t.Fatal("backspace removed too much")
	}
	modified(a, tcell.ModShift, tcell.KeyHome)
	press(a, tcell.KeyDelete)
	if a.draft().value != "" || a.draft().pos != 0 {
		t.Fatal("delete did not remove the selection")
	}
}

func TestSelectionVerticalWrappingAndEscape(t *testing.T) {
	a, s, _ := fixture(t, 42, 16)
	press(a, tcell.KeyEnter)
	a.insert("uno\ndos\ntres\ncuatro\ncinco\nseis")
	a.draw()
	modified(a, tcell.ModShift, tcell.KeyUp)
	expectSelection(t, a, "o\nseis")
	a.draw()
	x, y := a.layout.mainX+3, a.layout.inputY
	_, st, _ := s.Get(x+5, y+2)
	if st != a.p.styles[styleHighlight] {
		t.Fatal("selected newline not highlighted")
	}
	press(a, tcell.KeyEsc)
	if a.focus != composer || a.hasSelection() {
		t.Fatal("Esc should only clear the selection")
	}
	clickDrag(a, x+2, y+1, x+3, y+3)
	expectSelection(t, a, "atro\ncinco\nseis")
	clickDrag(a, x+3, y+3, x+2, y+1)
	expectSelection(t, a, "atro\ncinco\nseis")
	press(a, tcell.KeyCtrlA)
	expectSelection(t, a, a.draft().value)
	a.insert(strings.Repeat("x", a.layout.inputWidth) + " fin")
	a.draw()
	clickDrag(a, x, a.layout.inputY, x+2, a.layout.inputY+1)
	expectSelection(t, a, a.draft().value)
}

func TestReplacementCanJoinGraphemesAcrossSelection(t *testing.T) {
	a, _, _ := fixture(t, 96, 24)
	press(a, tcell.KeyEnter)
	d := a.draft()
	for _, tt := range []struct{ left, removed, right, paste string }{
		{"🇪", "x", "🇸", ""},
		{"e", "\n", "\u0301", ""},
		{"👩", "texto", "💻", "\u200d"},
	} {
		a.insert("[" + tt.left + tt.removed + tt.right + "]")
		start := 1 + len(tt.left)
		d.selectRange(start, start+len(tt.removed))
		if tt.paste == "" {
			press(a, tcell.KeyDelete)
		} else {
			press(a, tcell.KeyCtrlV)
			clipboardEvent(a, tt.paste)
		}
		want := "[" + tt.left + tt.paste + tt.right + "]"
		if d.value != want || d.pos != len(want)-1 || d.selecting {
			t.Fatalf("caret inside joined grapheme in %q at %d", d.value, d.pos)
		}
		press(a, tcell.KeyBackspace)
		if d.value != "[]" || d.pos != 1 {
			t.Fatalf("backspace split a joined grapheme: %q", d.value)
		}
		press(a, tcell.KeyCtrlU)
	}
}

func TestDragComposerAndSearchFields(t *testing.T) {
	a, s, _ := fixture(t, 102, 24)
	press(a, tcell.KeyEnter)
	a.insert("a界e\u0301👨‍👩‍👧‍👦b")
	a.draw()
	x, y := a.layout.mainX+3, a.layout.inputY
	clickDrag(a, x+2, y, x+5, y)
	expectSelection(t, a, "界e\u0301👨‍👩‍👧‍👦")
	if len(s.GetClipboardData()) != 0 {
		t.Fatal("selecting alone modified the clipboard")
	}
	clickDrag(a, x+1, y, x+1, y)
	typeText(a, "!")
	if a.draft().value != "a!界e\u0301👨‍👩‍👧‍👦b" {
		t.Fatal("click did not place the caret")
	}
	press(a, tcell.KeyCtrlF)
	typeText(a, "el tren")
	a.draw()
	clickDrag(a, x+3, a.layout.inputY, x+6, a.layout.inputY)
	expectSelection(t, a, "tren")
	if a.focus != findText {
		t.Fatal("drag closed the message search")
	}
	press(a, tcell.KeyCtrlK)
	typeText(a, "Clara")
	a.draw()
	clickDrag(a, 3, 2, 5, 2)
	expectSelection(t, a, "Cla")
	press(a, tcell.KeyEsc)
	if a.search.value != "Clara" || a.focus != findChat {
		t.Fatal("Esc cleared the filter before the selection")
	}
}

func TestHistoryDragCopiesContentOnlyAndSurvivesReflow(t *testing.T) {
	for _, mono := range []string{"", "1"} {
		t.Run("NO_COLOR="+mono, func(t *testing.T) {
			t.Setenv("NO_COLOR", mono)
			a, s, _ := fixture(t, 82, 20)
			press(a, tcell.KeyEnter)
			const first = "aquí va un texto que cruza varias líneas sin introducir cortes 👩‍💻"
			const last = "otra\nlínea"
			now := time.Now().Unix()
			page := model.Messages{Items: []model.Message{
				{ID: "one", Text: first, Edited: true, ReplyTo: "z", Timestamp: now - 86400},
				{ID: "gone", Kind: "deleted", Text: "never", Timestamp: now},
				{ID: "expired", Text: "never", Timestamp: now, ExpiresAt: now - 1},
				{ID: "two", Text: last, Timestamp: now},
			}}
			a.history.set(page)
			a.draw()
			h, l := &a.history, a.layout
			x, end := a.p.width-1-h.width, l.bodyRows+1
			start := end - len(h.rows) + 2 // skip the first date
			// A terminal which only delivers press and release must also work.
			a.event(tcell.NewEventMouse(x, start, tcell.Button1, 0))
			a.event(tcell.NewEventMouse(x+4, end, tcell.ButtonNone, 0))
			expectSelection(t, a, first+"\n"+last)
			a.draw()
			_, mark, _ := s.Get(x+2, start)
			if mark != a.p.styles[styleHighlight] || !strings.Contains(painted(s), "^C Copiar") {
				t.Fatal("missing history highlight or copy hint")
			}
			clickDrag(a, x+1, end, x+2, start)
			expectSelection(t, a, first+"\notra\nlí")
			s.SetSize(116, 22)
			a.event(tcell.NewEventResize(116, 22))
			a.draw()
			expectSelection(t, a, first+"\notra\nlí")
			press(a, tcell.KeyEsc)
			a.draw()
			expectSelection(t, a, "")
			if a.focus != composer || !strings.Contains(painted(s), "^C Salir") {
				t.Fatal("selection did not clear without leaving the chat")
			}
		})
	}
}

func TestHistorySelectionDoesNotSurviveChangedContent(t *testing.T) {
	a, _, _ := fixture(t, 94, 24)
	press(a, tcell.KeyEnter)
	msg := model.Message{ID: "first", Text: "select me", ExpiresAt: time.Now().Unix() + 20}
	a.history.set(model.Messages{Items: []model.Message{msg}})
	a.draw()
	x, y := a.p.width-1-a.history.width, 1+a.layout.bodyRows
	clickDrag(a, x, y, x+9, y)
	expectSelection(t, a, "select me")
	if a.history.selectedText(msg.ExpiresAt) != "" {
		t.Fatal("expired text remained copyable")
	}
	msg.Status = "delivered"
	a.history.set(model.Messages{Items: []model.Message{msg}})
	a.draw()
	expectSelection(t, a, "select me")
	msg.Text = "changed"
	a.history.set(model.Messages{Items: []model.Message{msg}})
	a.draw()
	expectSelection(t, a, "")
	clickDrag(a, x, y, x+4, y)
	press(a, tcell.KeyCtrlG)
	expectSelection(t, a, "")
}

func TestHistoryDragEndsOutsideText(t *testing.T) {
	a, s, _ := fixture(t, 100, 26)
	a.history.set(model.Messages{Items: []model.Message{
		{ID: "1", Text: "uno"}, {ID: "2", Text: "dos"},
		{ID: "3", Text: "nunca", Kind: "deleted"},
	}})
	a.draw()
	x, y := a.p.width-1-a.history.width, 1+a.layout.bodyRows
	clickDrag(a, x+2, y-1, x+2, 0)
	expectSelection(t, a, "uno\ndos")
	clickDrag(a, x, y-2, x, y+1)
	expectSelection(t, a, "uno\ndos")
	s.SetSize(40, 26)
	a.event(tcell.NewEventResize(40, 26))
	a.draw()
	if a.layout.mainWidth != 0 || a.hasSelection() {
		t.Fatal("text in a hidden conversation remained selected")
	}
}

func TestSelectionPreservesPartialRedraw(t *testing.T) {
	a, s, _ := fixture(t, 110, 30)
	m := &metered{Screen: s}
	a.p.screen = m
	press(a, tcell.KeyEnter)
	typeText(a, "pegar copiar")
	a.draw()
	modified(a, tcell.ModShift, tcell.KeyLeft)
	a.draw()
	if !strings.Contains(painted(s), "^C Copiar") {
		t.Fatal("selection advertised quit")
	}
	m.put, m.frames = 0, 0
	modified(a, tcell.ModShift, tcell.KeyLeft)
	a.draw()
	if m.put != 1 || m.frames != 1 {
		t.Fatalf("extending the selection wrote %d cells in %d frames", m.put, m.frames)
	}
	press(a, tcell.KeyRight)
	a.draw()
	if !strings.Contains(painted(s), "^C Salir") {
		t.Fatal("stale copy hint")
	}
}

func FuzzSelection(f *testing.F) {
	for _, text := range []string{"", "👩‍💻e\u0301🇪🇸", "a\n\n界", "👋🏾 café", "🔴\nA\u0302", "1️⃣ 2️⃣"} {
		f.Add(text, uint8(1), uint8(4))
	}
	f.Fuzz(func(t *testing.T, raw string, x1, x2 uint8) {
		if len(raw) > 1024 {
			t.Skip()
		}
		text := plain(raw, false)
		line := line{text: text}
		selection := lineCell(line, int(x1), 0).through(lineCell(line, int(x2), 0))
		start, end := selection.first.offset, selection.last.offset
		if start < 0 || end < start || end > len(text) || !utf8.ValidString(text[start:end]) {
			t.Fatal("invalid selection")
		}
		valid := map[int]bool{0: true}
		g := uniseg.NewGraphemes(text)
		for g.Next() {
			_, end := g.Positions()
			valid[end] = true
		}
		if !valid[start] || !valid[end] {
			t.Fatalf("split cluster at [%d,%d) in %q", start, end, text)
		}
		if start < len(text) {
			word := (textDrag{cell: selection, clicks: 2}).expand(text, 0, len(text))
			if !valid[word.first.offset] || !valid[word.last.offset] || word.first.offset > start || word.last.offset <= start {
				t.Fatalf("invalid word %v at %d in %q", word, start, text)
			}
		}
		e := editor{value: text, pos: start}
		e.horizontal(true, true, true)
		if !valid[e.pos] || e.pos < start {
			t.Fatalf("invalid next word at %d in %q", e.pos, text)
		}
		e.horizontal(false, true, true)
		if !valid[e.pos] {
			t.Fatalf("invalid previous word at %d in %q", e.pos, text)
		}
	})
}

// Measure ordinary input independently of the simulated screen's Show.
func BenchmarkEditorInput(b *testing.B) {
	a, _, _ := fixture(b, 120, 40)
	press(a, tcell.KeyEnter)
	a.insert("Escribiendo una frase")
	input := tcell.NewEventKey(tcell.KeyRune, 's', 0)
	erase := tcell.NewEventKey(tcell.KeyBackspace2, 0, 0)
	b.ReportAllocs()
	for b.Loop() {
		a.event(input)
		a.event(erase)
	}
}

func BenchmarkSelectAndReplace(b *testing.B) {
	for _, size := range []int{80, model.MaxTextBytes} {
		b.Run(fmt.Sprint(size), func(b *testing.B) {
			value := strings.Repeat("a", size)
			b.ReportAllocs()
			for b.Loop() {
				e := editor{value: value}
				e.selectRange(0, len(value))
				if !e.insert(value, model.MaxTextBytes) {
					b.Fatal("failed to replace")
				}
			}
		})
	}
}

func BenchmarkHistorySelection(b *testing.B) {
	for _, count := range []int{1, 100} {
		b.Run(fmt.Sprint(count), func(b *testing.B) {
			// A mouse drag extending across multiple large messages should
			// only assemble the text when the user explicitly copies it.
			body := strings.Repeat("x", model.MaxTextBytes)
			h := timeline{items: make([]model.Message, count), bodies: make([]string, count)}
			for i := range h.bodies {
				h.bodies[i] = body
			}
			h.selection = textRange{textPoint{}, textPoint{count - 1, len(body)}}
			b.ReportAllocs()
			for b.Loop() {
				if len(h.selectedText(0)) != count*(len(body)+1)-1 {
					b.Fatal("incomplete copy")
				}
			}
		})
	}
}

func TestDoubleAndTripleClick(t *testing.T) {
	a, _, _ := fixture(t, 100, 24)
	press(a, tcell.KeyEnter)
	a.insert("un cafe\u0301 caliente")
	a.draw()
	x, y := a.layout.mainX+3+5, a.layout.inputY
	for _, want := range []string{"", "cafe\u0301", "un cafe\u0301 caliente"} {
		clickDrag(a, x, y, x, y)
		expectSelection(t, a, want)
	}
	msg := model.Message{ID: "one", Text: "Una línea\ny otra 👩‍💻", Edited: true, ReplyTo: "original"}
	a.history.set(model.Messages{Items: []model.Message{msg}})
	a.draw()
	x, y = a.p.width-1-a.history.width+3, 1+a.layout.bodyRows
	for _, want := range []string{"", "otra", msg.Text} {
		clickDrag(a, x, y, x, y)
		expectSelection(t, a, want)
	}
}

func TestDragAcrossViewportEdges(t *testing.T) {
	a, _, _ := fixture(t, 90, 17)
	press(a, tcell.KeyEnter)
	a.insert("uno\ndos\ntres\ncuatro\ncinco\nseis")
	a.draw()
	x, y := a.layout.mainX+3, a.layout.inputY
	a.event(tcell.NewEventMouse(x+3, y+3, tcell.Button1, 0))
	a.event(tcell.NewEventMouse(x, y-1, tcell.Button1, 0))
	expectSelection(t, a, "tres\ncuatro\ncinco\nseis")
	for range 2 {
		if a.drag.after == nil {
			t.Fatal("no scroll scheduled")
		}
		a.scrollDrag()
		a.draw()
	}
	expectSelection(t, a, a.draft().value)
	a.event(tcell.NewEventMouse(x, y-1, tcell.ButtonNone, 0))
	if a.drag.after != nil || a.history.scroll != 0 {
		t.Fatal("kept scrolling or moved the history")
	}
	press(a, tcell.KeyCtrlU)
	msgs := make([]model.Message, 40)
	for i := range msgs {
		msgs[i] = model.Message{ID: fmt.Sprint(i), Text: fmt.Sprintf("msg %02d", i)}
	}
	a.history.set(model.Messages{Items: msgs, Next: "older"})
	a.draw()
	x, y = a.p.width-1-a.history.width, 1+a.layout.bodyRows
	a.event(tcell.NewEventMouse(x+5, y, tcell.Button1, 0))
	a.event(tcell.NewEventMouse(x, 1, tcell.Button1, 0))
	for range 60 {
		if a.drag.after == nil {
			break
		}
		a.scrollDrag()
		a.draw()
	}
	a.event(tcell.NewEventMouse(x, 1, tcell.ButtonNone, 0))
	got := a.selectedText()
	if !strings.HasPrefix(got, "msg 00\n") || !strings.HasSuffix(got, "\nmsg 39") || strings.Count(got, "\n") != 39 || a.history.current() != "" || a.drag.after != nil {
		t.Fatalf("auto-scroll copied the wrong rows or paged: %q", got)
	}
}

func TestMouseInScrolledSearch(t *testing.T) {
	a, _, _ := fixture(t, 80, 24)
	press(a, tcell.KeyCtrlK)
	a.insert("abcdefghijklmnopqrstuvwxyz0123456789")
	a.draw()
	start := a.search.left
	if start <= 0 {
		t.Fatal("expected scrolled search")
	}
	a.event(tcell.NewEventMouse(5, 2, tcell.Button1, 0))
	a.draw()
	a.event(tcell.NewEventMouse(10, 2, tcell.ButtonNone, 0))
	expectSelection(t, a, a.search.value[start+2:start+8])
}

func TestSearchSelectionScrollsByGrapheme(t *testing.T) {
	for _, k := range []tcell.Key{tcell.KeyCtrlK, tcell.KeyCtrlF} {
		a, _, _ := fixture(t, 80, 24)
		press(a, k)
		const text = "👩‍💻" + "123456789012345678901234567890123456789012345678901234567890" + "e\u0301"
		a.insert(text)
		a.draw()
		x, width := a.searchBounds()
		y := a.layout.inputY
		if k == tcell.KeyCtrlK {
			y = 2
		}
		drag := func(from, to int) {
			a.event(tcell.NewEventMouse(from, y, tcell.Button1, 0))
			a.event(tcell.NewEventMouse(to, y, tcell.Button1, 0))
			a.draw()
			for i := 0; i < len(text) && a.drag.after != nil; i++ {
				a.scrollDrag()
				a.draw()
			}
			a.event(tcell.NewEventMouse(to, y, tcell.ButtonNone, 0))
			expectSelection(t, a, text)
		}
		drag(x+width-1, x-1)
		drag(x, x+width)
	}
}
