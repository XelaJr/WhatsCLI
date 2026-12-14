package tui

import (
	"os"
	"strings"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
)

type palette struct {
	text, bold, muted, line, accent, name, warning, selected, active tcell.Style
}

func colors(s tcell.Screen) palette {
	base := tcell.StyleDefault
	if os.Getenv("NO_COLOR") != "" || s.Colors() < 16 {
		return palette{
			text: base, bold: base.Bold(true), muted: base.Dim(true), line: base.Dim(true),
			accent: base.Bold(true), name: base, warning: base.Underline(true),
			selected: base.Reverse(true), active: base.Reverse(true).Bold(true),
		}
	}
	// Both foreground and background are explicit, including in light terminals.
	base = base.Background(tcell.NewHexColor(0x12171e))
	fg := func(rgb int32) tcell.Style { return base.Foreground(tcell.NewHexColor(rgb)) }
	text := fg(0xd9e1eb)
	return palette{
		text: text, bold: text.Bold(true), muted: fg(0x95a6ba), line: fg(0x405063),
		accent: fg(0x77dfc0).Bold(true), name: fg(0xa6c8f2),
		warning:  fg(0xffc478),
		selected: text.Background(tcell.NewHexColor(0x253444)).Bold(true),
		active:   fg(0xb4f4df).Background(tcell.NewHexColor(0x1d403d)).Bold(true),
	}
}

type pixel struct {
	glyph string
	style tcell.Style
}

// tcell marks cells dirty even when they are put back to their original value
// after clearing a row. Diffing final frames prevents a single keystroke from
// retransmitting the conversation over a terminal connection.
type painter struct {
	screen tcell.Screen
	palette
	width, height    int
	frame, last      []pixel
	cursorX, cursorY int
	lastX, lastY     int
}

func newPainter(s tcell.Screen) *painter { return &painter{screen: s, palette: colors(s)} }

func (p *painter) begin() {
	w, h := p.screen.Size()
	if w != p.width || h != p.height {
		p.width, p.height = w, h
		p.frame, p.last = make([]pixel, w*h), make([]pixel, w*h)
	}
	for i := range p.frame {
		p.frame[i] = pixel{" ", p.text}
	}
	p.cursorX, p.cursorY = -1, -1
}

func (p *painter) show(sync bool) {
	changed := sync || p.cursorX != p.lastX || p.cursorY != p.lastY
	for i, cell := range p.frame {
		if cell.glyph != "" && cell != p.last[i] {
			p.screen.Put(i%p.width, i/p.width, cell.glyph, cell.style)
			changed = true
		}
	}
	p.last, p.frame = p.frame, p.last
	if !changed {
		return
	}
	p.lastX, p.lastY = p.cursorX, p.cursorY
	p.screen.ShowCursor(p.cursorX, p.cursorY)
	if sync {
		p.screen.Sync()
	} else {
		p.screen.Show()
	}
}

func (p *painter) put(x, y, width int, s string, style tcell.Style) int {
	if y < 0 || y >= p.height || x < 0 {
		return x
	}
	end := min(p.width, x+width)
	state := -1
	for x < end && s != "" {
		g, rest, w, next := uniseg.FirstGraphemeClusterInString(s, state)
		state, s = next, rest
		if w == 0 {
			continue
		}
		// Avoid unbounded combining sequences and unsupported widths.
		if len(g) > 96 || w > 2 {
			g, w = "�", 1
		}
		if x+w > end {
			break
		}
		i := y*p.width + x
		p.frame[i] = pixel{g, style}
		if w == 2 {
			p.frame[i+1] = pixel{}
		}
		x += w
	}
	return x
}

func (p *painter) center(y int, s string, style tcell.Style) {
	s = elide(s, p.width)
	p.put((p.width-cells(s))/2, y, p.width, s, style)
}

func (p *painter) fill(x, y, width int, g string, style tcell.Style) {
	if y < 0 || y >= p.height {
		return
	}
	for i := max(x, 0); i < min(p.width, x+width); i++ {
		p.frame[y*p.width+i] = pixel{g, style}
	}
}

func (p *painter) rule(x, y, width int) { p.fill(x, y, width, "─", p.line) }

func (p *painter) input(x, y, width int, e editor) {
	s, caret := e.window(width)
	p.put(x, y, width, s, p.bold)
	p.cursorX, p.cursorY = x+caret, y
}

func (p *painter) hints(y int, items ...string) {
	x := 1
	for _, item := range items {
		key, action, _ := strings.Cut(item, " ")
		if x+cells(item) > p.width {
			continue
		}
		x = p.put(x, y, p.width-x, key, p.accent) + 1
		x = p.put(x, y, p.width-x, action, p.muted) + 3
	}
}
