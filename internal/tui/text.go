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
	n := len(s)
	i := 0
	if multiline {
		for i < n {
			b := s[i]
			if (b >= ' ' && b <= '~') || b == '\n' {
				i++
				continue
			}
			if b < utf8.RuneSelf {
				break
			}
			if b == 0xc2 && i+1 < n {
				b1 := s[i+1]
				if b1 >= 0xa0 && b1 <= 0xbf && b1 != 0xad {
					i += 2
					continue
				}
				break
			}
			if b >= 0xc3 && b <= 0xd7 && i+1 < n && s[i+1]&0xc0 == 0x80 {
				i += 2
				continue
			}
			if b == 0xf0 && i+3 < n && s[i+1] == 0x9f && s[i+2]&0xc0 == 0x80 && s[i+3]&0xc0 == 0x80 {
				i += 4
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && sz == 1 {
				break
			}
			if r == '\u2028' || r == '\u2029' || unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c') {
				break
			}
			i += sz
		}
	} else {
		for i < n {
			b := s[i]
			if b >= ' ' && b <= '~' {
				i++
				continue
			}
			if b < utf8.RuneSelf {
				break
			}
			if b == 0xc2 && i+1 < n {
				b1 := s[i+1]
				if b1 >= 0xa0 && b1 <= 0xbf && b1 != 0xad {
					i += 2
					continue
				}
				break
			}
			if b >= 0xc3 && b <= 0xd7 && i+1 < n && s[i+1]&0xc0 == 0x80 {
				i += 2
				continue
			}
			if b == 0xf0 && i+3 < n && s[i+1] == 0x9f && s[i+2]&0xc0 == 0x80 && s[i+3]&0xc0 == 0x80 {
				i += 4
				continue
			}
			r, sz := utf8.DecodeRuneInString(s[i:])
			if r == utf8.RuneError && sz == 1 {
				break
			}
			if r == '\u2028' || r == '\u2029' || unicode.IsControl(r) || (unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c') {
				break
			}
			i += sz
		}
	}
	if i == n {
		return s
	}
	var out strings.Builder
	out.Grow(n)
	out.WriteString(s[:i])
	for i < n {
		b := s[i]
		if b < utf8.RuneSelf {
			if (b >= ' ' && b <= '~') || (multiline && b == '\n') {
				out.WriteByte(b)
				i++
				continue
			}
			switch b {
			case '\r':
				if i+1 < n && s[i+1] == '\n' {
					i++
				}
				if multiline {
					out.WriteByte('\n')
				} else {
					out.WriteByte(' ')
				}
			case '\n':
				out.WriteByte(' ')
			case '\t':
				out.WriteByte(' ')
			}
			i++
			continue
		}
		r, sz := utf8.DecodeRuneInString(s[i:])
		i += sz
		switch {
		case r == '\u2028' || r == '\u2029':
			if multiline {
				out.WriteByte('\n')
			} else {
				out.WriteByte(' ')
			}
		case unicode.IsControl(r):
		case unicode.Is(unicode.Cf, r) && r != '\u200d' && r != '\u200c':
		default:
			out.WriteRune(r)
		}
	}
	return out.String()
}

func cells(s string) int {
	n := len(s)
	w := 0
	i := 0
	for i < n {
		r, sz, ok := nextSafeSingleCell(s, i)
		if !ok || !canFollowDirectly(s, i+sz) {
			return w + uniseg.StringWidth(s[i:])
		}
		_ = r
		w++
		i += sz
	}
	return w
}

// fit returns a prefix that ends at a grapheme boundary.
func fit(s string, width int) string {
	if width <= 0 || s == "" {
		return ""
	}
	n := len(s)
	i := 0
	for i < n && width > 0 {
		_, sz, ok := nextSafeSingleCell(s, i)
		if !ok || !canFollowDirectly(s, i+sz) {
			break
		}
		i += sz
		width--
	}
	if i == n || width == 0 {
		return s[:i]
	}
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

func wrapInto(dst []line, text string, width int) []line {
	dst = dst[:0]
	walkLines(text, width, func(l line) { dst = append(dst, l) })
	return dst
}

func walkLines(text string, width int, yield func(line)) {
	width = max(2, width)
	n := len(text)
	start, i, col, breakAt := 0, 0, 0, 0
	state := -1
	for i < n {
		b := text[i]
		if b == '\n' {
			yield(line{text[start:i], start})
			i++
			start, col, breakAt, state = i, 0, 0, -1
			continue
		}
		var step, w, next int
		var isSpace bool
		if _, sz, ok := nextSafeSingleCell(text, i); ok && canFollowDirectly(text, i+sz) {
			step, w, next = sz, 1, -1
			isSpace = b == ' '
		} else {
			var g string
			g, _, w, next = uniseg.FirstGraphemeClusterInString(text[i:], state)
			step = len(g)
			isSpace = g == " "
		}
		if isSpace && col == width {
			yield(line{text[start:i], start})
			i += step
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
		i += step
		col += w
		state = next
		if isSpace && i-start > 1 {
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

func (e editor) layoutInto(dst []line, width int) (lines []line, x, y int) {
	lines = wrapInto(dst, e.value, width)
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
