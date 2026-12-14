package tui

import (
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/rivo/uniseg"
)

// Plain text is the only format we accept from a remote user. In particular,
// a name cannot start a second row, set a window title, inject a bidi override,
// activate a hyperlink or write to the terminal clipboard.
func plain(s string, multiline bool) string {
	for i := 0; ; i++ {
		if i == len(s) {
			return s
		}
		if (s[i] < ' ' || s[i] > '~') && !(multiline && s[i] == '\n') {
			break
		}
	}
	s = strings.ReplaceAll(s, "\r\n", "\n")
	return strings.Map(func(r rune) rune {
		switch {
		case r == '\n' || r == '\r' || r == '\u2028' || r == '\u2029':
			if multiline {
				return '\n'
			}
			return ' '
		case r == '\t':
			return ' '
		case unicode.IsControl(r):
			return -1
		case unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c':
			return -1
		}
		return r
	}, s)
}

func cells(s string) int { return uniseg.StringWidth(s) }

// fit returns a prefix that ends at a grapheme boundary.
func fit(s string, width int) string {
	i := 0
	state := -1
	for len(s) > i {
		cluster, _, size, next := uniseg.FirstGraphemeClusterInString(s[i:], state)
		if size > width {
			break
		}
		i += len(cluster)
		width -= size
		state = next
	}
	return s[:i]
}

func elide(s string, width int) string {
	if width < 1 {
		return ""
	}
	if len(s) <= width || len(fit(s, width)) == len(s) {
		return s
	}
	return fit(s, width-1) + "…"
}

type line struct {
	text  string
	start int // byte offset in the source text
}

// wrap is also used by the composer. It breaks words only when necessary and
// records original byte offsets, including at a space used as a line break.
func wrap(text string, width int) []line {
	var lines []line
	walkLines(text, width, func(l line) { lines = append(lines, l) })
	return lines
}

func walkLines(text string, width int, yield func(line)) {
	width = max(2, width)
	start, i, col, breakAt := 0, 0, 0, 0
	state := -1
	for i < len(text) {
		// An ASCII letter may still be followed by a combining mark.
		// Only skip grapheme segmentation if both bytes are ASCII.
		g, w, next := text[i:i+1], 1, -1
		if text[i] >= utf8.RuneSelf || (i+1 < len(text) && text[i+1] >= utf8.RuneSelf) {
			g, _, w, next = uniseg.FirstGraphemeClusterInString(text[i:], state)
		}
		if g == "\n" || (g == " " && col == width) {
			yield(line{text[start:i], start})
			i++
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		if w+col > width && i > start {
			if breakAt > start {
				i = breakAt
			}
			yield(line{text[start:i], start})
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		i += len(g)
		col += w
		state = next
		if g == " " && i-start > 1 {
			breakAt = i
		}
	}
	yield(line{text[start:], start})
}

// Editor positions are byte indices at grapheme boundaries, never rune counts
// or terminal columns. This lets Backspace remove a whole emoji, for example.
type editor struct {
	value string
	pos   int
}

func (e *editor) insert(s string, limit int) bool {
	if len(s) > limit-len(e.value) {
		return false
	}
	e.value = e.value[:e.pos] + s + e.value[e.pos:]
	e.pos += len(s)
	// Inserting a joiner or a flag in the middle can merge the clusters
	// on either side of the cursor.
	if e.pos > 0 && e.pos < len(e.value) {
		e.pos = e.after(e.before(e.pos))
	}
	return true
}

func (e editor) before(pos int) int {
	if pos == 0 {
		return 0
	}
	if e.value[pos-1] < utf8.RuneSelf {
		return pos - 1
	}
	// Only the current logical line can contribute to the last cluster.
	i := strings.LastIndexByte(e.value[:pos], '\n') + 1
	state := -1
	for {
		g, _, _, next := uniseg.FirstGraphemeClusterInString(e.value[i:pos], state)
		if i+len(g) >= pos {
			return i
		}
		i += len(g)
		state = next
	}
}

func (e editor) after(pos int) int {
	g, _, _, _ := uniseg.FirstGraphemeClusterInString(e.value[pos:], -1)
	return pos + len(g)
}

func (e *editor) erase(start, end int) {
	e.value = e.value[:start] + e.value[end:]
	e.pos = start
}

func (e *editor) eraseWord() {
	prefix := strings.TrimRightFunc(e.value[:e.pos], unicode.IsSpace)
	i := strings.LastIndexFunc(prefix, unicode.IsSpace)
	if i >= 0 {
		_, size := utf8.DecodeRuneInString(prefix[i:])
		i += size
	} else {
		i = 0
	}
	e.erase(i, e.pos)
}

func (e editor) layout(width int) (lines []line, x, y int) {
	lines = wrap(e.value, width)
	for y+1 < len(lines) && lines[y+1].start <= e.pos {
		y++
	}
	x = cells(e.value[lines[y].start:e.pos])
	return
}

func (e *editor) vertical(direction, width int) {
	lines, x, y := e.layout(width)
	next := y + direction
	if next < 0 || next >= len(lines) {
		return
	}
	target := lines[next]
	end := target.start + len(fit(target.text, x))
	// A cursor at a soft line boundary belongs to the following line.
	if next+1 < len(lines) && end == lines[next+1].start && end > target.start {
		end = e.before(end)
	}
	e.pos = end
}

// window shows the part of a single-line editor that includes the caret.
func (e editor) window(width int) (string, int) {
	x := cells(e.value[:e.pos])
	start := 0
	state := -1
	for x >= width && start < e.pos {
		g, _, w, next := uniseg.FirstGraphemeClusterInString(e.value[start:], state)
		start += len(g)
		x -= w
		state = next
	}
	return fit(e.value[start:], width), x
}
