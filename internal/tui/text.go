package tui

import (
	"sort"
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
		for i+8 <= n {
			b0, b1, b2, b3 := s[i], s[i+1], s[i+2], s[i+3]
			b4, b5, b6, b7 := s[i+4], s[i+5], s[i+6], s[i+7]
			if ((b0 >= ' ' && b0 <= '~') || b0 == '\n') &&
				((b1 >= ' ' && b1 <= '~') || b1 == '\n') &&
				((b2 >= ' ' && b2 <= '~') || b2 == '\n') &&
				((b3 >= ' ' && b3 <= '~') || b3 == '\n') &&
				((b4 >= ' ' && b4 <= '~') || b4 == '\n') &&
				((b5 >= ' ' && b5 <= '~') || b5 == '\n') &&
				((b6 >= ' ' && b6 <= '~') || b6 == '\n') &&
				((b7 >= ' ' && b7 <= '~') || b7 == '\n') {
				i += 8
				continue
			}
			break
		}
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
			if b >= 0xe4 && b <= 0xe9 && i+2 < n && s[i+1]&0xc0 == 0x80 && s[i+2]&0xc0 == 0x80 {
				i += 3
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
		for i+8 <= n {
			b0, b1, b2, b3 := s[i], s[i+1], s[i+2], s[i+3]
			b4, b5, b6, b7 := s[i+4], s[i+5], s[i+6], s[i+7]
			if (b0 >= ' ' && b0 <= '~') && (b1 >= ' ' && b1 <= '~') &&
				(b2 >= ' ' && b2 <= '~') && (b3 >= ' ' && b3 <= '~') &&
				(b4 >= ' ' && b4 <= '~') && (b5 >= ' ' && b5 <= '~') &&
				(b6 >= ' ' && b6 <= '~') && (b7 >= ' ' && b7 <= '~') {
				i += 8
				continue
			}
			break
		}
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
			if b >= 0xe4 && b <= 0xe9 && i+2 < n && s[i+1]&0xc0 == 0x80 && s[i+2]&0xc0 == 0x80 {
				i += 3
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
		_, sz, ok := nextSafeSingleCell(s, i)
		if !ok || !canFollowDirectly(s, i+sz) {
			break
		}
		w++
		i += sz
	}
	if i == n {
		return w
	}
	rest := s[i:]
	state := -1
	for rest != "" {
		_, nextRest, cw, next := uniseg.FirstGraphemeClusterInString(rest, state)
		w += cw
		state, rest = next, nextRest
		if state == 0 && rest != "" {
			j := 0
			m := len(rest)
			for j < m {
				_, sz, ok := nextSafeSingleCell(rest, j)
				if !ok || !canFollowDirectly(rest, j+sz) {
					break
				}
				w++
				j += sz
			}
			if j > 0 {
				rest = rest[j:]
				state = -1
			}
		}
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
	for i < n {
		cluster, _, size, next := uniseg.FirstGraphemeClusterInString(s[i:], state)
		if size > width {
			break
		}
		i += len(cluster)
		width -= size
		state = next
		if state == 0 && width > 0 && i < n {
			for i < n && width > 0 {
				_, sz, ok := nextSafeSingleCell(s, i)
				if !ok || !canFollowDirectly(s, i+sz) {
					break
				}
				i += sz
				width--
			}
			state = -1
		}
	}
	return s[:i]
}

// Single-pass elide: avoids scanning the prefix twice when truncation occurs.
func elide(s string, width int) string {
	if width < 1 {
		return ""
	}
	if len(s) <= width {
		return s
	}
	n := len(s)
	i := 0
	rem := width
	cut := 0
	for i < n && rem > 0 {
		_, sz, ok := nextSafeSingleCell(s, i)
		if !ok || !canFollowDirectly(s, i+sz) {
			break
		}
		if rem == 1 {
			cut = i
		}
		i += sz
		rem--
	}
	if i == n {
		return s
	}
	if rem == 0 {
		return s[:cut] + "…"
	}
	// The single-cell prefix already fits alongside the ellipsis,
	// even if the next grapheme takes all remaining columns.
	cut = i
	state := -1
	for i < n {
		cluster, _, size, next := uniseg.FirstGraphemeClusterInString(s[i:], state)
		if size > rem {
			return s[:cut] + "…"
		}
		if rem > 1 && size <= rem-1 {
			cut = i + len(cluster)
		}
		i += len(cluster)
		rem -= size
		state = next
	}
	return s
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
		if b < utf8.RuneSelf {
			if b >= ' ' && b <= '~' && (i+1 == n || text[i+1] < utf8.RuneSelf || text[i+1] == 0xc3) {
				step, w, next = 1, 1, -1
				isSpace = b == ' '
			} else if _, sz, ok := nextSafeSingleCell(text, i); ok && canFollowDirectly(text, i+sz) {
				step, w, next = sz, 1, -1
				isSpace = b == ' '
			} else {
				var g string
				g, _, w, next = uniseg.FirstGraphemeClusterInString(text[i:], state)
				step = len(g)
				isSpace = g == " "
			}
		} else if b == 0xc3 && i+1 < n && text[i+1]&0xc0 == 0x80 && (i+2 == n || text[i+2] < utf8.RuneSelf || text[i+2] == 0xc3) {
			step, w, next = 2, 1, -1
		} else if _, sz, ok := nextSafeSingleCell(text, i); ok && canFollowDirectly(text, i+sz) {
			step, w, next = sz, 1, -1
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
	value     string
	pos       int
	anchor    int
	left      int // first visible byte in a horizontally scrolling search field
	selecting bool
}

// bounds returns a half-open range, or the insertion point twice when the
// selection is empty. The caret can be at either end of the range.
func (e editor) bounds() (int, int) {
	if !e.selecting {
		return e.pos, e.pos
	}
	return min(e.anchor, e.pos), max(e.anchor, e.pos)
}

func (e *editor) selectRange(anchor, pos int) {
	e.anchor, e.pos, e.selecting = anchor, pos, anchor != pos
}

func (e *editor) moveTo(pos int, extend bool) {
	if !extend {
		e.pos, e.selecting = pos, false
		return
	}
	if !e.selecting {
		e.anchor = e.pos
	}
	e.selectRange(e.anchor, pos)
}

func (e *editor) insert(s string, limit int) bool {
	start, end := e.bounds()
	if len(s) > limit-len(e.value)+(end-start) {
		return false
	}
	e.replace(start, end, s)
	return true
}

func (e *editor) replace(start, end int, s string) {
	e.pos, e.selecting, e.left = start+len(s), false, 0
	// Typing and backspacing at the end never need a suffix or a
	// grapheme-boundary scan. This also covers replacing the whole field.
	if end == len(e.value) {
		if s == "" && start > 0 {
			e.value = e.value[:start]
		} else {
			e.value = e.value[:start] + s
		}
		return
	}
	e.value = e.value[:start] + s + e.value[end:]
	// Either insertion or deletion can join two adjacent clusters.
	if e.pos > 0 && e.pos < len(e.value) {
		if e.value[e.pos-1] < utf8.RuneSelf && e.value[e.pos] < utf8.RuneSelf &&
			e.value[e.pos-1] != '\r' {
			return
		}
		e.pos = e.after(e.before(e.pos))
	}
}

func (e editor) before(pos int) int {
	if pos == 0 {
		return 0
	}
	b := e.value[pos-1]
	if b < utf8.RuneSelf {
		return pos - 1
	}
	// Fast O(1) path for precomposed Latin-1 (Spanish accents á, é, í, ó, ú, ñ, etc.)
	// when preceded by ASCII or start of string (guaranteed standalone grapheme).
	if pos >= 2 {
		prev := e.value[pos-2]
		if (prev == 0xc3 && b >= 0x80 && b <= 0xbf) || (prev == 0xc2 && b >= 0xa0 && b <= 0xbf && b != 0xad) {
			if pos == 2 || e.value[pos-3] < utf8.RuneSelf {
				return pos - 2
			}
		}
	}
	// Walk back to the nearest safe ASCII boundary, keeping one preceding ASCII
	// base rune in case pos ends with a combining mark (e.g. "e\u0301").
	i := pos - 1
	for i > 0 {
		c := e.value[i-1]
		if c == '\n' {
			break
		}
		if c >= ' ' && c <= '~' {
			i--
			break
		}
		i--
	}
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
	if pos >= len(e.value) {
		return pos
	}
	if _, sz, ok := nextSafeSingleCell(e.value, pos); ok && canFollowDirectly(e.value, pos+sz) {
		return pos + sz
	}
	g, _, _, _ := uniseg.FirstGraphemeClusterInString(e.value[pos:], -1)
	return pos + len(g)
}

func (e *editor) erase(start, end int) {
	e.replace(start, end, "")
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
	return e.layoutInto(nil, width)
}

func (e editor) layoutInto(dst []line, width int) (lines []line, x, y int) {
	lines = wrapInto(dst, e.value, width)
	if len(lines) < len(dst) {
		clear(dst[len(lines):])
	}
	x, y = e.caret(lines)
	return
}

func (e editor) caret(lines []line) (x, y int) {
	y = len(lines) - 1
	if y > 0 && e.pos < lines[y].start {
		y = sort.Search(len(lines), func(i int) bool { return lines[i].start > e.pos }) - 1
	}
	return cells(e.value[lines[y].start:e.pos]), y
}

func (e *editor) horizontal(right, extend, word bool) {
	if !extend && e.selecting {
		lo, hi := e.bounds()
		if right {
			lo = hi
		}
		e.moveTo(lo, false)
		return
	}
	var next int
	switch {
	case word && right:
		_, rest, state := uniseg.FirstWordInString(e.value[e.pos:], -1)
		for rest != "" {
			w, tail, st := uniseg.FirstWordInString(rest, state)
			if strings.TrimSpace(w) != "" {
				break
			}
			rest, state = tail, st
		}
		next = len(e.value) - len(rest)
	case word:
		for rest, state := e.value[:e.pos], -1; rest != ""; {
			w, tail, st := uniseg.FirstWordInString(rest, state)
			if strings.TrimSpace(w) != "" {
				next = e.pos - len(rest)
			}
			rest, state = tail, st
		}
	case right:
		next = e.after(e.pos)
	default:
		next = e.before(e.pos)
	}
	e.moveTo(next, extend)
}

func (e *editor) verticalWith(direction int, lines []line, x, y int, extend bool) {
	next := y + direction
	if next < 0 || next >= len(lines) {
		if extend {
			if next < 0 {
				e.moveTo(0, true)
			} else {
				e.moveTo(len(e.value), true)
			}
		} else {
			e.selecting = false
		}
		return
	}
	target := lines[next]
	end := target.start + len(fit(target.text, x))
	// A cursor at a soft line boundary belongs to the following line.
	if next+1 < len(lines) && end == lines[next+1].start && end > target.start {
		end = e.before(end)
	}
	e.moveTo(end, extend)
}

// window shows the part of a single-line editor that includes the caret.
func (e editor) window(width int) (string, int) {
	l, x := e.visible(width)
	return l.text, x
}

func (e *editor) visible(width int) (line, int) {
	// Clicking or dragging inside a scrolled field must not shift the
	// text underneath the pointer while the caret is still in view.
	start := min(e.left, e.pos)
	if start > 0 && cells(e.value) < width {
		start = 0
	}
	x := cells(e.value[start:e.pos])
	state := -1
	for x >= width && start < e.pos {
		g, _, w, next := uniseg.FirstGraphemeClusterInString(e.value[start:], state)
		start += len(g)
		x -= w
		state = next
	}
	e.left = start
	return line{fit(e.value[start:], width), start}, x
}
