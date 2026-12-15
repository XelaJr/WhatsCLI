package tui

import (
	"os"
	"strings"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
	"github.com/rivo/uniseg"
)

type styleID uint8

const (
	styleText styleID = iota
	styleBold
	styleMuted
	styleMutedItalic
	styleLine
	styleAccent
	styleName
	styleWarning
	styleSelected
	styleActive
	styleQR
	styleCount
	styleImage // packed RGB pair, outside the fixed palette
)

const backgroundRGB = 0x12171e

type palette struct {
	styles                                                                               [styleCount]tcell.Style
	colorCount                                                                           int
	monochrome                                                                           bool
	text, bold, muted, mutedItalic, line, accent, name, warning, selected, active, qrInk styleID
}

func colors(s tcell.Screen) palette {
	p := palette{
		colorCount: s.Colors(),
		text:       styleText, bold: styleBold, muted: styleMuted, mutedItalic: styleMutedItalic,
		line: styleLine, accent: styleAccent, name: styleName, warning: styleWarning,
		selected: styleSelected, active: styleActive, qrInk: styleQR,
	}
	base := tcell.StyleDefault
	p.styles[styleQR] = base.Foreground(tcell.NewHexColor(0x000000)).Background(tcell.NewHexColor(0xffffff))
	if os.Getenv("NO_COLOR") != "" || p.colorCount < 16 {
		p.monochrome = true
		p.styles[styleText] = base
		p.styles[styleBold] = base.Bold(true)
		p.styles[styleMuted] = base.Dim(true)
		p.styles[styleMutedItalic] = base.Dim(true).Italic(true)
		p.styles[styleLine] = base.Dim(true)
		p.styles[styleAccent] = base.Bold(true)
		p.styles[styleName] = base
		p.styles[styleWarning] = base.Underline(true)
		p.styles[styleSelected] = base.Reverse(true)
		p.styles[styleActive] = base.Reverse(true).Bold(true)
		return p
	}
	// Both foreground and background are explicit, including in light terminals.
	base = base.Background(tcell.NewHexColor(backgroundRGB))
	fg := func(rgb int32) tcell.Style { return base.Foreground(tcell.NewHexColor(rgb)) }
	text := fg(0xd9e1eb)
	muted := fg(0x95a6ba)
	p.styles[styleText] = text
	p.styles[styleBold] = text.Bold(true)
	p.styles[styleMuted] = muted
	p.styles[styleMutedItalic] = muted.Italic(true)
	p.styles[styleLine] = fg(0x405063)
	p.styles[styleAccent] = fg(0x77dfc0).Bold(true)
	p.styles[styleName] = fg(0xa6c8f2)
	p.styles[styleWarning] = fg(0xffc478)
	p.styles[styleSelected] = text.Background(tcell.NewHexColor(0x253444)).Bold(true)
	p.styles[styleActive] = fg(0xb4f4df).Background(tcell.NewHexColor(0x1d403d)).Bold(true)
	return p
}

// Precomputed 1-byte ASCII strings avoid allocations on changed cells in show().
var asciiStrings = func() [128]string {
	var a [128]string
	for i := range a {
		a[i] = string(rune(i))
	}
	return a
}()

func glyphString(r rune) string {
	if uint32(r) < 128 {
		return asciiStrings[r]
	}
	switch r {
	case '─':
		return "─"
	case '│':
		return "│"
	case '┼':
		return "┼"
	case '┴':
		return "┴"
	case '├':
		return "├"
	case '▌':
		return "▌"
	case '✓':
		return "✓"
	case '…':
		return "…"
	case '›':
		return "›"
	case '‹':
		return "‹"
	case '↳':
		return "↳"
	case '█':
		return "█"
	case '▀':
		return "▀"
	case '▄':
		return "▄"
	case '↑':
		return "↑"
	case '↓':
		return "↓"
	case '●':
		return "●"
	case '○':
		return "○"
	case '◌':
		return "◌"
	case '✎':
		return "✎"
	case '—':
		return "—"
	case '\uFFFD':
		return "\uFFFD"
	default:
		return string(r)
	}
}

// pixel is 8 bytes with zero pointers so frame clears and diffs avoid GC write
// barriers and compare as a single 64-bit word for normal cells.
// r > 0: single rune; r == 0: wide continuation; r == -1: cluster at clusters[extra-1].
// For styleImage, r stores the top RGB + 1 and lower/extra the bottom RGB.
type pixel struct {
	r     rune
	style styleID
	lower uint8
	extra uint16
}

// tcell marks cells dirty even when they are put back to their original value
// after clearing a row. Diffing final frames prevents a single keystroke from
// retransmitting the conversation over a terminal connection.
type painter struct {
	screen tcell.Screen
	palette
	graphics            *terminalGraphics
	tty                 *imageTTY
	protocol            imageProtocol
	reports             <-chan terminalReport
	probed              bool
	width, height       int
	frame, last, blank  []pixel
	clusters, prevClust []string
	cursorX, cursorY    int
	lastX, lastY        int
}

func newPainter(s tcell.Screen) *painter {
	p := &painter{screen: s, palette: colors(s), protocol: terminalProtocol()}
	if tty, ok := s.Tty(); ok && tty != nil {
		p.tty, _ = tty.(*imageTTY)
		// The text palette and bitmap capabilities are independent. Some
		// XTerm profiles advertise eight ANSI colors and full Sixel support.
		if os.Getenv("NO_COLOR") == "" && p.protocol != textProtocol {
			if p.tty != nil {
				p.reports = p.tty.report
			}
			if p.protocol != autoProtocol {
				p.graphics = &terminalGraphics{out: tty, protocol: p.protocol, eraseBG: p.eraseBackground()}
			}
		}
	}
	return p
}

func (p *painter) begin() {
	w, h := p.screen.Size()
	if w != p.width || h != p.height {
		p.width, p.height = w, h
		n := w * h
		p.frame = make([]pixel, n)
		p.last = make([]pixel, n)
		p.blank = make([]pixel, n)
		blankCell := pixel{r: ' ', style: styleText}
		for i := range p.blank {
			p.blank[i] = blankCell
		}
		p.clusters = p.clusters[:0]
		p.prevClust = p.prevClust[:0]
	}
	copy(p.frame, p.blank)
	p.clusters = p.clusters[:0]
	p.cursorX, p.cursorY = -1, -1
}

func (p *painter) show(sync bool) {
	if p.graphics != nil {
		p.graphics.removeHidden(sync)
		defer p.graphics.show()
	}
	changed := sync || p.cursorX != p.lastX || p.cursorY != p.lastY
	w, h := p.width, p.height
	frame, last := p.frame, p.last
	for y := range h {
		rowOff := y * w
		fRow := frame[rowOff : rowOff+w]
		lRow := last[rowOff : rowOff+w]
		for x := range w {
			cell := fRow[x]
			if cell.r == 0 {
				continue
			}
			prev := lRow[x]
			if cell.r > 0 {
				if cell == prev {
					continue
				}
				if cell.style == styleImage {
					fg := p.imageColor(cell.r - 1)
					bg := p.imageColor(int32(cell.lower)<<16 | int32(cell.extra))
					p.screen.Put(x, y, "▀", tcell.StyleDefault.Foreground(fg).Background(bg))
				} else {
					p.screen.Put(x, y, glyphString(cell.r), p.styles[cell.style])
				}
				changed = true
				continue
			}
			// Multi-rune grapheme cluster (r == -1).
			g := p.clusters[cell.extra-1]
			if prev.r == -1 && prev.style == cell.style && p.prevClust[prev.extra-1] == g {
				continue
			}
			p.screen.Put(x, y, g, p.styles[cell.style])
			changed = true
		}
	}
	p.last, p.frame = p.frame, p.last
	p.prevClust, p.clusters = p.clusters, p.prevClust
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

// isSafeSingleCellRune returns true for UTF-8 bytes at s[i:] that are guaranteed
// to be a single-column, non-extending, non-joining standalone grapheme starter
// (printable ASCII or precomposed Latin-1 except soft hyphen U+00AD).
func nextSafeSingleCell(s string, i int) (r rune, size int, ok bool) {
	b := s[i]
	if b < utf8.RuneSelf {
		if b < 0x20 || b == 0x7f {
			return 0, 0, false
		}
		return rune(b), 1, true
	}
	if b == 0xc2 && i+1 < len(s) {
		b1 := s[i+1]
		if b1 >= 0xa0 && b1 <= 0xbf && b1 != 0xad {
			return rune(b1), 2, true
		}
		return 0, 0, false
	}
	if b == 0xc3 && i+1 < len(s) {
		b1 := s[i+1]
		if b1 >= 0x80 && b1 <= 0xbf {
			return rune(0xc0 + (b1 - 0x80)), 2, true
		}
	}
	return 0, 0, false
}

func canFollowDirectly(s string, nextIdx int) bool {
	if nextIdx >= len(s) {
		return true
	}
	b := s[nextIdx]
	if b < utf8.RuneSelf {
		return true
	}
	if b == 0xc2 && nextIdx+1 < len(s) {
		b1 := s[nextIdx+1]
		return b1 >= 0xa0 && b1 <= 0xbf && b1 != 0xad
	}
	if b == 0xc3 && nextIdx+1 < len(s) {
		b1 := s[nextIdx+1]
		return b1 >= 0x80 && b1 <= 0xbf
	}
	return false
}

func (p *painter) put(x, y, width int, s string, style styleID) int {
	if y < 0 || y >= p.height || x < 0 || width <= 0 || s == "" {
		return x
	}
	end := min(p.width, x+width)
	row := p.frame[y*p.width : (y+1)*p.width]
	i := 0
	n := len(s)
	// Fast path for ASCII and precomposed Latin-1 runs.
	for x < end && i < n {
		b := s[i]
		if b >= ' ' && b <= '~' && (i+1 == n || s[i+1] < utf8.RuneSelf || s[i+1] == 0xc3) {
			row[x] = pixel{r: rune(b), style: style}
			x++
			i++
			continue
		}
		if b == 0xc3 && i+1 < n && s[i+1]&0xc0 == 0x80 && (i+2 == n || s[i+2] < utf8.RuneSelf || s[i+2] == 0xc3) {
			row[x] = pixel{r: rune(0xc0 + (s[i+1] - 0x80)), style: style}
			x++
			i += 2
			continue
		}
		r, sz, ok := nextSafeSingleCell(s, i)
		if !ok || !canFollowDirectly(s, i+sz) {
			break
		}
		row[x] = pixel{r: r, style: style}
		x++
		i += sz
	}
	if x >= end || i >= n {
		return x
	}
	rest := s[i:]
	state := -1
	for x < end && rest != "" {
		g, nextRest, w, next := uniseg.FirstGraphemeClusterInString(rest, state)
		state, rest = next, nextRest
		if w == 0 {
			continue
		}
		// Avoid unbounded combining sequences and unsupported widths.
		if len(g) > 96 || w > 2 {
			g, w = "\uFFFD", 1
		}
		if x+w > end {
			break
		}
		r, rsz := utf8.DecodeRuneInString(g)
		if rsz == len(g) && r > 0 {
			row[x] = pixel{r: r, style: style}
		} else {
			if len(p.clusters) < 65535 {
				p.clusters = append(p.clusters, g)
				row[x] = pixel{r: -1, style: style, extra: uint16(len(p.clusters))}
			} else {
				row[x] = pixel{r: '\uFFFD', style: style}
				w = 1
			}
		}
		if w == 2 {
			row[x+1] = pixel{}
		}
		x += w
		// Re-enter fast ASCII/Latin-1 loop if state reset and next char is safe.
		if state == 0 && rest != "" && x < end {
			j := 0
			m := len(rest)
			for x < end && j < m {
				r, sz, ok := nextSafeSingleCell(rest, j)
				if !ok || !canFollowDirectly(rest, j+sz) {
					break
				}
				row[x] = pixel{r: r, style: style}
				x++
				j += sz
			}
			if j > 0 {
				rest = rest[j:]
				state = -1
			}
		}
	}
	return x
}

func (p *painter) putRune(x, y int, r rune, style styleID) {
	if y >= 0 && y < p.height && x >= 0 && x < p.width {
		p.frame[y*p.width+x] = pixel{r: r, style: style}
	}
}

func (p *painter) putASCII(x, y, width int, b []byte, style styleID) int {
	if y < 0 || y >= p.height || x < 0 || width <= 0 || len(b) == 0 {
		return x
	}
	end := min(p.width, x+width)
	row := p.frame[y*p.width : (y+1)*p.width]
	for i := 0; i < len(b) && x < end; i++ {
		row[x] = pixel{r: rune(b[i]), style: style}
		x++
	}
	return x
}

func (p *painter) center(y int, s string, style styleID) {
	s = elide(s, p.width)
	p.put((p.width-cells(s))/2, y, p.width, s, style)
}

func (p *painter) fill(x, y, width int, r rune, style styleID) {
	if y < 0 || y >= p.height || width <= 0 {
		return
	}
	lo := max(x, 0)
	hi := min(p.width, x+width)
	cell := pixel{r: r, style: style}
	row := p.frame[y*p.width : (y+1)*p.width]
	for i := lo; i < hi; i++ {
		row[i] = cell
	}
}

func (p *painter) rule(x, y, width int) { p.fill(x, y, width, '─', p.line) }

func (p *painter) input(x, y, width int, e editor) {
	s, caret := e.window(width)
	p.put(x, y, width, s, p.bold)
	p.cursorX, p.cursorY = x+caret, y
}

func (p *painter) hints(y int, items ...string) {
	p.hintsFrom(1, y, items...)
}

func (p *painter) hintsFrom(x, y int, items ...string) int {
	gap := 3
	if p.width < 100 {
		gap = 2
	}
	for _, item := range items {
		key, action, _ := strings.Cut(item, " ")
		if x+cells(item) > p.width {
			continue
		}
		x = p.put(x, y, p.width-x, key, p.accent) + 1
		x = p.put(x, y, p.width-x, action, p.muted) + gap
	}
	return x
}
