package tui

import (
	"image"
	"strings"
	"time"

	"github.com/rivo/uniseg"
)

const (
	replyPrefix  = "↳ "
	editedSuffix = "  (editado)"
)

// Selections refer to sanitized source bytes, not screen cells. Reflowing a
// message can't add line breaks to the clipboard or move a selection to a
// different message. A new page or changed bodies invalidate the range.
type textPoint struct{ item, offset int }

type textRange struct{ first, last textPoint }

func (r textRange) active() bool { return r.first != r.last }

func (r textRange) through(to textRange) textRange {
	if to.first.item < r.first.item || to.first.item == r.first.item && to.first.offset < r.first.offset {
		return textRange{to.first, r.last}
	}
	return textRange{r.first, to.last}
}

// Decorations are drawn with the body but aren't part of the message.
func (h *timeline) bodyBounds(i int) (lo, hi int) {
	m := h.items[i]
	hi = len(h.bodies[i])
	if m.Kind == "deleted" || hi == 0 {
		return 0, 0
	}
	if m.ReplyTo != "" {
		lo = len(replyPrefix)
	}
	if m.Edited {
		hi -= len(editedSuffix)
	}
	return lo, hi
}

func (h *timeline) selectedBounds(i int) (int, int) {
	s := h.selection
	if i < s.first.item || i > s.last.item {
		return 0, 0
	}
	lo, hi := h.bodyBounds(i)
	if i == s.first.item {
		lo = max(lo, s.first.offset)
	}
	if i == s.last.item {
		hi = min(hi, s.last.offset)
	}
	return lo, hi
}

func (h *timeline) selectedText(now int64) string {
	s := h.selection
	if !s.active() || s.last.item >= len(h.bodies) {
		return ""
	}
	// Compute the exact size before joining a page. An entire page can
	// exceed 1.5 MiB. A range within one message needs no allocation.
	size := 0
	for i := s.first.item; i <= s.last.item; i++ {
		lo, hi := h.selectedBounds(i)
		if lo >= hi {
			continue
		}
		if expiry := h.items[i].ExpiresAt; expiry > 0 && expiry <= now {
			return "" // the expiry event may still be queued
		}
		if s.first.item == s.last.item {
			return h.bodies[i][lo:hi]
		}
		if size > 0 {
			size++
		}
		size += hi - lo
	}
	var out strings.Builder
	out.Grow(size)
	for i := s.first.item; i <= s.last.item; i++ {
		lo, hi := h.selectedBounds(i)
		if lo >= hi {
			continue
		}
		if out.Len() != 0 {
			out.WriteByte('\n')
		}
		out.WriteString(h.bodies[i][lo:hi])
	}
	return out.String()
}

func (a *app) hasSelection() bool {
	if a.history.selection.active() || a.focus == selectReply && a.history.reply != "" {
		return true
	}
	e := a.focusedEditor()
	return e != nil && e.selecting
}

// Inspecting a selection or drawing a footer must never allocate a draft.
func (a *app) focusedEditor() *editor {
	switch a.focus {
	case composer:
		if d := a.drafts[a.selected.ID]; d != nil && !a.opts.ReadOnly {
			return &d.editor
		}
	case findChat:
		return &a.search
	case findText:
		return &a.history.search
	}
	return nil
}

func (a *app) clearSelection() bool {
	had := a.history.selection.active()
	a.history.selection = textRange{}
	if e := a.focusedEditor(); e != nil && e.selecting {
		e.selecting = false
		had = true
	}
	return had
}

func (a *app) selectedText() string {
	if a.history.selection.active() {
		return a.history.selectedText(time.Now().Unix())
	}
	if e := a.focusedEditor(); e != nil && e.selecting {
		lo, hi := e.bounds()
		return e.value[lo:hi]
	}
	if a.focus == selectReply && a.history.reply != "" {
		for _, m := range a.history.items {
			if m.ID == a.history.reply && m.Kind != "deleted" && (m.ExpiresAt == 0 || m.ExpiresAt > time.Now().Unix()) {
				return plain(m.Text, true)
			}
		}
	}
	return ""
}

type dragKind uint8

const (
	noDrag dragKind = iota
	ignoreDrag
	dragField
	dragHistory
)

type textDrag struct {
	kind   dragKind
	origin image.Point
	cell   textRange
	rev    uint64
	clicks int
	when   time.Time
	edge   int
	after  <-chan time.Time
}

func (d *textDrag) press(p image.Point, now time.Time) {
	n := 1
	if d.origin == p && d.clicks < 3 && now.Sub(d.when) <= 400*time.Millisecond {
		n += d.clicks
	}
	*d = textDrag{kind: ignoreDrag, origin: p, clicks: n, when: now}
}

func (d textDrag) expand(text string, lo, hi int) textRange {
	i := d.cell.first.item
	if d.clicks == 2 {
		for rest, state := text[lo:hi], -1; rest != ""; {
			word, tail, next := uniseg.FirstWordInString(rest, state)
			if lo+len(word) > d.cell.first.offset {
				hi = lo + len(word)
				break
			}
			lo += len(word)
			rest, state = tail, next
		}
	}
	return textRange{textPoint{i, lo}, textPoint{i, hi}}
}

func lineCell(l line, col, item int) textRange {
	// Both cells of a wide glyph refer to the same grapheme. Beyond the
	// visible text, click exactly at the end (without copying padding).
	start := len(fit(l.text, col))
	end := start
	if start < len(l.text) && col >= 0 {
		end = (editor{value: l.text}).after(start)
	}
	return textRange{textPoint{item, l.start + start}, textPoint{item, l.start + end}}
}

func (a *app) searchBounds() (x, width int) {
	if a.focus == findChat {
		return 3, a.layout.sidebar - 4
	}
	return a.layout.mainX + 3, a.layout.inputWidth
}

func (a *app) fieldCell(e *editor, x, y int) textRange {
	if a.focus == findChat || a.focus == findText {
		left, width := a.searchBounds()
		ln, _ := e.visible(width)
		return lineCell(ln, x-left, 0)
	}
	l := a.layout
	lines, _, _ := a.cachedComposerLayout(a.draft(), l.inputWidth)
	row := a.composerStart + y - l.inputY
	if row < 0 {
		return textRange{}
	}
	if row >= len(lines) {
		end := textPoint{offset: len(e.value)}
		return textRange{end, end}
	}
	return lineCell(lines[row], x-l.mainX-3, 0)
}

func (a *app) historyCell(x, y int) (textRange, bool) {
	l, h := a.layout, &a.history
	if l.mainWidth == 0 || len(h.rows) == 0 || h.loading {
		return textRange{}, false
	}
	index := len(h.rows) - h.scroll - l.bodyRows + y - 2
	if index < 0 || index >= len(h.rows) || h.rows[index].start < 0 {
		return textRange{}, false
	}
	r := h.rows[index]
	i := int(r.item)
	lo, hi := h.bodyBounds(i)
	if lo >= hi {
		return textRange{}, false
	}
	col := x - (l.mainX + l.mainWidth - 1 - h.width)
	cell := lineCell(line{h.content(r), int(r.start)}, col, i)
	cell.first.offset = min(hi, max(lo, cell.first.offset))
	cell.last.offset = min(hi, max(lo, cell.last.offset))
	return cell, true
}

// A release over a date, an image or the empty area above a short chat
// still selects up to the nearest text on the side of the anchor.
func (a *app) dragHistoryCell(x, y, originY int) (textRange, bool) {
	step, edge := -1, a.p.width
	if y < originY {
		step, edge = 1, 0
	}
	for y >= 2 && y < a.layout.bodyRows+2 {
		if cell, ok := a.historyCell(x, y); ok {
			return cell, true
		}
		if y == originY {
			break
		}
		y, x = y+step, edge
	}
	return textRange{}, false
}

func (a *app) beginFieldDrag(x, y int) {
	e, _ := a.editor()
	if e == nil {
		return
	}
	cell := a.fieldCell(e, x, y)
	e.moveTo(cell.first.offset, false)
	a.drag.kind, a.drag.cell = dragField, cell
}

// Mouse terminals may deliver only press and release. Use the final position
// too, and never turn a drag across a sidebar or a photo into a second click.
func (a *app) continueDrag(x, y int, released bool) {
	d := a.drag
	if d.kind == noDrag {
		return
	}
	same := d.origin == image.Pt(x, y)
	if released {
		a.drag = textDrag{}
		if same && d.cell.active() {
			a.drag.origin, a.drag.when, a.drag.clicks = d.origin, d.when, d.clicks
		}
	}
	if !same && (d.kind == dragHistory || d.kind == dragField) {
		x, y = a.dragEdge(x, y, d.kind, released)
	} else {
		a.drag.after = nil
	}
	switch d.kind {
	case dragField:
		if e := a.focusedEditor(); e != nil && d.cell.last.offset <= len(e.value) {
			cell := a.fieldCell(e, x, y)
			if same && released && d.clicks > 1 && d.cell.active() {
				r := d.expand(e.value, 0, len(e.value))
				e.selectRange(r.first.offset, r.last.offset)
			} else if same {
				e.moveTo(d.cell.first.offset, false)
			} else if cell.first.offset < d.cell.first.offset {
				e.selectRange(d.cell.last.offset, cell.first.offset)
			} else {
				e.selectRange(d.cell.first.offset, cell.last.offset)
			}
		}
	case dragHistory:
		if d.rev != a.history.rev || d.cell.first.item >= len(a.history.bodies) {
			return
		}
		if same && released && d.clicks > 1 && d.cell.active() {
			i := d.cell.first.item
			lo, hi := a.history.bodyBounds(i)
			a.history.selection = d.expand(a.history.bodies[i], lo, hi)
		} else if same {
			a.history.selection = textRange{}
		} else if cell, ok := a.dragHistoryCell(x, y, d.origin.Y); ok {
			a.history.selection = d.cell.through(cell)
		}
	}
}

const dragInterval = 80 * time.Millisecond

// Dragging beyond a pane scrolls only that pane, never another history
// page. There is no polling or mouse-motion traffic while the pointer is idle.
func (a *app) dragEdge(x, y int, kind dragKind, released bool) (int, int) {
	pos, start, end := y, a.layout.inputY, a.p.height-2
	if kind == dragHistory {
		start, end = 2, 2+a.layout.bodyRows
	} else if a.focus != composer {
		left, width := a.searchBounds()
		pos, start, end = x, left, left+width
	}
	switch {
	case pos < start:
		x, y, a.drag.edge = 0, start, -1
	case pos >= end:
		x, y, a.drag.edge = a.p.width, end-1, 1
	default:
		a.drag.after = nil
		return x, y
	}
	if !released && a.drag.after == nil {
		a.drag.after = time.After(dragInterval)
	}
	return x, y
}

func (a *app) scrollDrag() {
	d := &a.drag
	d.after = nil
	if !a.chatActive() || !a.interactive() || a.layout.tooSmall {
		return
	}
	switch d.kind {
	case dragHistory:
		scroll := a.history.scroll - d.edge
		if d.rev != a.history.rev || scroll < 0 || scroll > len(a.history.rows)-a.layout.bodyRows {
			return
		}
		a.history.scroll = scroll
	case dragField:
		if a.focus == findChat || a.focus == findText {
			e := a.focusedEditor()
			prev := e.pos
			e.horizontal(d.edge > 0, true, false)
			if prev != e.pos {
				d.after = time.After(dragInterval)
			}
			return
		}
		start := a.composerStart + d.edge
		if a.focus != composer || start < 0 || start+a.p.height-2-a.layout.inputY > len(a.composerLines) {
			return
		}
		a.composerStart = start
	default:
		return
	}
	if d.edge < 0 {
		a.continueDrag(0, 0, false)
	} else {
		a.continueDrag(a.p.width, a.p.height, false)
	}
}
