package tui

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
)

func TestEditorUsesGraphemes(t *testing.T) {
	a, _, _ := fixture(t, 90, 25)
	press(a, tcell.KeyEnter)
	typeText(a, "¡Hola! e\u0301👨‍👩‍👧‍👦🇪🇸界")
	d := a.draft()
	for _, want := range []string{"¡Hola! e\u0301👨‍👩‍👧‍👦🇪🇸", "¡Hola! e\u0301👨‍👩‍👧‍👦", "¡Hola! e\u0301", "¡Hola! "} {
		press(a, tcell.KeyBackspace2)
		if d.value != want || d.pos != len(want) {
			t.Fatalf("split cluster: got %q at %d, want %q", d.value, d.pos, want)
		}
	}
	typeText(a, "mundo")
	press(a, tcell.KeyCtrlW)
	if d.value != "¡Hola! " {
		t.Fatal("erase word")
	}
	press(a, tcell.KeyHome, tcell.KeyRight, tcell.KeyDelete)
	typeText(a, "h")
	if d.value != "¡hola! " {
		t.Fatal("insert at cursor")
	}
	press(a, tcell.KeyEnd, tcell.KeyCtrlJ)
	typeText(a, "adiós")
	press(a, tcell.KeyUp)
	if d.pos != len("¡hola") {
		t.Fatalf("bad vertical move %d", d.pos)
	}
	press(a, tcell.KeyDown, tcell.KeyLeft, tcell.KeyDelete)
	if !strings.HasSuffix(d.value, "adió") {
		t.Fatal("delete after vertical move")
	}
	press(a, tcell.KeyCtrlU)
	if d.pos != 0 || d.value != "" {
		t.Fatal("clear")
	}
}

func TestTextWrapAndWindow(t *testing.T) {
	lines := wrap("uno dos tres\n東京 🌍", 8)
	for i, want := range []string{"uno dos ", "tres", "東京 🌍"} {
		if i >= len(lines) || lines[i].text != want {
			t.Fatalf("bad wrapping %+v", lines)
		}
	}
	e := editor{}
	e.insert("hola 世界", 100)
	s, x := e.window(5)
	if s != "世界" || x != 4 {
		t.Fatalf("bad window %q at %d", s, x)
	}
	if elide("hola🌍", 5) != "hola…" {
		t.Fatal("elide cut a glyph")
	}
	if got := elide("Ana María ❤️ casa", 10); got != "Ana María…" {
		t.Fatalf("elide dropped text before an emoji: %q", got)
	}
	if e.insert("too long", len(e.value)+1) {
		t.Fatal("accepted oversized insert")
	}
}

func FuzzEditor(f *testing.F) {
	for _, seed := range []string{"", "hi", "a\n\nb", "👩‍💻🇲🇽👍🏻", "e\u0301\t\x00\u202d", "中文 広告"} {
		f.Add(seed, uint8(4))
	}
	f.Fuzz(func(t *testing.T, text string, n uint8) {
		if len(text) > 512 {
			t.Skip()
		}
		text = plain(text, true)
		w := int(n) + 2
		e := editor{value: text, pos: len(text)}
		for e.pos > 0 {
			lines, x, y := e.layout(w)
			if x < 0 || y < 0 || y >= len(lines) || !utf8.ValidString(e.value) {
				t.Fatal("invalid layout")
			}
			before := e.before(e.pos)
			if before >= e.pos || before < 0 {
				t.Fatal("movement didn't make progress")
			}
			e.erase(before, e.pos)
		}
		if e.value != "" {
			t.Fatal("leftover text")
		}
	})
}
