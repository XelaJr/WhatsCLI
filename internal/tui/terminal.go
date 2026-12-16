package tui

import (
	"image"
	"io"
	"math"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/gdamore/tcell/v2"
)

type imageProtocol uint8

const (
	kittyProtocol imageProtocol = iota
	sixelProtocol
	itermProtocol
	textProtocol
	autoProtocol
)

// A shell name says nothing about the terminal hosting it. Only use a known
// graphics protocol or one the terminal itself advertised via Primary DA.
func terminalProtocol() imageProtocol {
	switch strings.ToLower(os.Getenv("WHATSCLI_GRAPHICS")) {
	case "kitty":
		return kittyProtocol
	case "iterm":
		return itermProtocol
	case "sixel":
		return sixelProtocol
	case "text", "window":
		return textProtocol
	}
	term := os.Getenv("TERM")
	if os.Getenv("TMUX") != "" || os.Getenv("STY") != "" || term == "dumb" || term == "linux" ||
		strings.HasPrefix(term, "tmux") || strings.HasPrefix(term, "screen") {
		return textProtocol
	}
	switch term {
	case "xterm-kitty", "xterm-ghostty", "wezterm":
		return kittyProtocol
	}
	switch os.Getenv("TERM_PROGRAM") {
	case "iTerm.app":
		return itermProtocol
	case "WezTerm", "ghostty":
		return kittyProtocol
	}
	if konsolePNG() {
		// Prefer a lossless image with an exact height. Konsole rounds
		// Sixel heights to six-pixel bands, erasing the following line.
		return itermProtocol
	}
	return autoProtocol
}

func konsolePNG() bool {
	version, _ := strconv.Atoi(os.Getenv("KONSOLE_VERSION"))
	return version >= 230400 // inline PNG and ReportCellSize
}

type terminalReport struct {
	sixel    bool
	cell     image.Point
	area     image.Point
	physical image.Point // iTerm2 reports logical points and the Retina scale
}

// Observe the same bytes tcell already reads. Never open a second reader,
// steal a key, delay Escape or echo any of the user's text.
type imageTTY struct {
	tcell.Tty
	output  sync.Mutex
	until   atomic.Int64
	report  chan terminalReport
	parser  reportParser // used only on the tcell input goroutine
	probeID int64
	askedDA bool // owned by the UI goroutine
}

func newTerminalScreen() (tcell.Screen, error) {
	if tty, err := tcell.NewDevTty(); err == nil {
		tap := &imageTTY{Tty: tty, report: make(chan terminalReport, 1)}
		if s, err := tcell.NewTerminfoScreenFromTty(tap); err == nil {
			return s, nil
		}
		_ = tty.Close()
	}
	return tcell.NewScreen()
}

func (t *imageTTY) Write(p []byte) (int, error) {
	// tcell can paint on resize from another goroutine. Keep each graphics
	// command intact even when splitting it for WriteConsoleW.
	t.output.Lock()
	defer t.output.Unlock()
	total := 0
	for len(p) > 0 {
		n := len(p)
		if n > 16384 {
			n = 16384
			for n > 0 && p[n]&0xc0 == 0x80 {
				n--
			}
			if n == 0 {
				return total, io.ErrShortWrite
			}
		}
		written, err := t.Tty.Write(p[:n])
		total += written
		if err != nil {
			return total, err
		}
		if written != n {
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}

func (t *imageTTY) probe(protocol imageProtocol) {
	t.until.Store(time.Now().Add(2 * time.Second).UnixNano())
	if protocol == itermProtocol {
		// In iTerm2 both CSI replies use logical points, rounded to integers.
		_, _ = t.Write([]byte("\x1b]1337;ReportCellSize\x1b\\"))
	}
	// CSI 16 t returns the height and width of a cell. Some emulators only
	// support the overall pixel size (CSI 14 t). Neither is a keyboard query.
	query := "\x1b[16t\x1b[14t"
	if protocol == autoProtocol && !t.askedDA {
		t.askedDA = true
		query += "\x1b[c"
	}
	_, _ = t.Write([]byte(query))
}

func (t *imageTTY) Read(p []byte) (int, error) {
	n, err := t.Tty.Read(p)
	until := t.until.Load()
	if n <= 0 || until == 0 {
		return n, err
	}
	if until != t.probeID {
		t.probeID = until
		t.parser = reportParser{paste: t.parser.paste}
	}
	enabled := time.Now().UnixNano() <= until
	if !enabled && !t.parser.paste && t.parser.n == 0 {
		t.until.CompareAndSwap(until, 0)
		return n, err
	}
	if (enabled || t.parser.paste || t.parser.n != 0) && t.parser.feed(p[:n]) && enabled {
		select {
		case <-t.report:
		default:
		}
		t.report <- t.parser.report
	}
	return n, err
}

type reportParser struct {
	report terminalReport
	paste  bool
	osc    bool
	n      int
	buf    [96]byte
}

func (r *reportParser) feed(in []byte) bool {
	const prefix = "1337;ReportCellSize="
	before := r.report
	for i, c := range in {
		switch {
		case r.osc:
			// Accept only a bounded cell-size report. Never collect any
			// other OSC payload (such as clipboard data).
			if c == '\a' || c == 0x1b {
				if r.n > len(prefix) && !r.paste {
					r.parseCellSize(string(r.buf[len(prefix):r.n]))
				}
				r.n, r.osc = 0, false
			} else if r.n < len(prefix) && c == prefix[r.n] ||
				r.n >= len(prefix) && r.n < len(r.buf) && (c == '.' || c == ';' || c >= '0' && c <= '9') {
				r.buf[r.n] = c
				r.n++
			} else {
				r.n, r.osc = 0, false
			}
		case c == 0x1b:
			r.n = 1
		case r.n == 1 && c == ']':
			r.osc, r.n = true, 0
		case r.n == 1 && c == '[':
			r.n = 2
		case r.n >= 2 && r.n < len(r.buf) && (c == '?' || c == ';' || c >= '0' && c <= '9'):
			r.buf[r.n] = c
			r.n++
		default:
			if r.n > 2 && (c == 'c' || c == 't' || c == '~') {
				r.parse(string(r.buf[2:r.n]), c)
				if c == 'c' && r.buf[2] == '?' && !r.paste {
					// tcell treats even a private DA1 reply as Shift+Right.
					// Finish it as an ignored report instead. Only changing
					// the final byte works across reads without buffering Esc.
					in[i] = 't'
				}
			}
			r.n = 0
		}
	}
	return before != r.report
}

func (r *reportParser) parseCellSize(s string) {
	fields := strings.Split(s, ";")
	if len(fields) != 2 && len(fields) != 3 {
		return
	}
	scale := 1.0
	if len(fields) == 3 {
		scale, _ = strconv.ParseFloat(fields[2], 64)
	}
	h, _ := strconv.ParseFloat(fields[0], 64)
	w, _ := strconv.ParseFloat(fields[1], 64)
	w, h = math.Round(w*scale), math.Round(h*scale)
	if scale > 0 && scale <= 8 && w >= 1 && w <= 128 && h >= 1 && h <= 256 {
		r.report.physical = image.Pt(int(w), int(h))
	}
}

func (r *reportParser) parse(params string, final byte) {
	if final == '~' {
		if params == "200" || params == "201" {
			r.paste = params == "200"
		}
		return
	}
	if r.paste {
		return
	}
	fields := strings.Split(params, ";")
	switch final {
	case 'c':
		if !strings.HasPrefix(params, "?") {
			return
		}
		// The first field is the terminal class. Only an extension 4
		// in the remaining fields advertises Sixel.
		for _, code := range fields[1:] {
			if code == "4" {
				r.report.sixel = true
			}
		}
	case 't':
		if len(fields) != 3 {
			return
		}
		y, ey := strconv.Atoi(fields[1])
		x, ex := strconv.Atoi(fields[2])
		if ex != nil || ey != nil || y < 1 || x < 1 {
			return
		}
		switch fields[0] {
		case "6":
			if x <= 128 && y <= 256 {
				r.report.cell = image.Pt(x, y)
			}
		case "4":
			if x <= 65536 && y <= 65536 {
				r.report.area = image.Pt(x, y)
			}
		}
	}
}

func (a *app) terminalReport(r terminalReport) {
	p := a.p
	if p.tty == nil || p.reports == nil {
		return
	}
	if p.graphics == nil {
		if !r.sixel || p.protocol != autoProtocol {
			return
		}
		a.clearPreviews()
		p.graphics = &terminalGraphics{out: p.tty, protocol: sixelProtocol, eraseBG: p.eraseBackground()}
	}
	g := p.graphics
	cell := r.cell
	if g.protocol == itermProtocol && r.physical != (image.Point{}) {
		cell = r.physical
	}
	if cell == (image.Point{}) && p.width > 0 && p.height > 0 {
		cell = image.Pt(r.area.X/p.width, r.area.Y/p.height)
	}
	if cell.X > 0 && cell.Y > 0 && cell.X <= 128 && cell.Y <= 256 && g.reported != cell {
		g.reported, g.resized = cell, true
	}
}
