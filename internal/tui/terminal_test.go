package tui

import (
	"bytes"
	"image"
	"io"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/gdamore/tcell/v2"
)

func TestGraphicsUsesTheHostNotTheShell(t *testing.T) {
	t.Setenv("KONSOLE_VERSION", "")
	for _, test := range []struct {
		term, program, tmux, force string
		want                       imageProtocol
	}{
		{"", "", "", "", autoProtocol},
		{"xterm-256color", "Apple_Terminal", "", "", autoProtocol},
		{"xterm-256color", "iTerm.app", "", "", itermProtocol},
		{"xterm-256color", "WezTerm", "", "", kittyProtocol},
		{"xterm-ghostty", "", "", "", kittyProtocol},
		{"xterm-kitty", "", "", "", kittyProtocol},
		{"xterm-kitty", "", "tmux", "", textProtocol},
		{"screen-256color", "iTerm.app", "", "", textProtocol},
		{"xterm-kitty", "", "", "text", textProtocol},
		{"xterm-kitty", "", "", "window", textProtocol},
		{"xterm", "", "", "SIXEL", sixelProtocol},
	} {
		t.Setenv("TERM", test.term)
		t.Setenv("TERM_PROGRAM", test.program)
		t.Setenv("TMUX", test.tmux)
		t.Setenv("STY", "")
		t.Setenv("WT_SESSION", "a-session-id")
		t.Setenv("WHATSCLI_GRAPHICS", test.force)
		if got := terminalProtocol(); got != test.want {
			t.Errorf("%+v got %d", test, got)
		}
	}
}

func TestKonsoleUsesLosslessInlineImages(t *testing.T) {
	for _, k := range []string{"WHATSCLI_GRAPHICS", "TMUX", "STY", "TERM_PROGRAM"} {
		t.Setenv(k, "")
	}
	t.Setenv("TERM", "xterm-256color")
	t.Setenv("KONSOLE_VERSION", "230400")
	if terminalProtocol() != itermProtocol {
		t.Fatal("expected inline PNGs in Konsole")
	}
	t.Setenv("KONSOLE_VERSION", "220800")
	if terminalProtocol() != autoProtocol {
		t.Fatal("an older version should use advertised capabilities")
	}
}

func TestTerminalReports(t *testing.T) {
	var p reportParser
	for _, in := range []string{
		"4;6c", "\x1b[?4;1;2c", "\x1b[6;0;1t", "\x1b[4;70000;1t", "\x1b[6;300;2t",
		"\x1b[?" + strings.Repeat("0", 120) + ";4c", "\x1b]1337;ReportCellSize=1;1;999\a",
		"\x1b[200~\x1b[?61;4c\x1b[6;20;10t\x1b]1337;ReportCellSize=20;10;2\a\x1b[201~",
	} {
		if p.feed([]byte(in)) {
			t.Fatalf("spurious report for %q", in)
		}
	}
	in := "\x1b[?61;4;6;7;22c\x1b[4;720;1100t\x1b[6;20;10t\x1b]1337;ReportCellSize=17.50;8.00;2.0\x1b\\"
	for _, b := range []byte(in) {
		p.feed([]byte{b})
	}
	report := p.report
	if !report.sixel || report.area != image.Pt(1100, 720) || report.cell != image.Pt(10, 20) ||
		report.physical != image.Pt(16, 35) {
		t.Fatalf("unexpected split reports %+v", report)
	}
	a, _, _ := fixture(t, 110, 36)
	a.p.tty = &imageTTY{report: make(chan terminalReport, 1)}
	a.p.reports = a.p.tty.report
	a.p.protocol = autoProtocol
	a.terminalReport(terminalReport{area: report.area})
	if a.p.graphics != nil {
		t.Fatal("enabled graphics solely on a window size response")
	}
	a.terminalReport(terminalReport{sixel: true, area: report.area})
	if g := a.p.graphics; g == nil || g.protocol != sixelProtocol || g.cellSize() != report.cell {
		t.Fatal("failed to negotiate Sixel and virtual cell size")
	}
	a.p.graphics.protocol = itermProtocol
	a.terminalReport(report)
	if a.p.graphics.cellSize() != report.physical {
		t.Fatal("rounded logical points overrode the measured Retina cell")
	}
}

type tapTTY struct {
	tcell.Tty
	input  *bytes.Buffer
	output bytes.Buffer
}

func (t *tapTTY) Read(buf []byte) (int, error) { return t.input.Read(buf) }
func (t *tapTTY) Write(buf []byte) (int, error) {
	if !utf8.Valid(buf) || len(buf) > 16384 {
		return 0, io.ErrShortWrite
	}
	return t.output.Write(buf)
}

func TestProbePassesThroughKeysAndStopsListening(t *testing.T) {
	ioTTY := &tapTTY{input: new(bytes.Buffer)}
	tap := &imageTTY{Tty: ioTTY, report: make(chan terminalReport, 1)}
	read := func(s string) {
		ioTTY.input.WriteString(s)
		data, err := io.ReadAll(tap)
		if err != nil || string(data) != s {
			t.Fatal("input tap altered the key stream")
		}
	}
	read("\x1b[?61;4c")
	if len(tap.report) != 0 {
		t.Fatal("listening before opt-in")
	}
	tap.probe(autoProtocol)
	read("hola\x1b[6;20")
	read(";10t\x1b[?61;4")
	ioTTY.input.WriteString("c!")
	if tail, err := io.ReadAll(tap); err != nil || string(tail) != "t!" {
		t.Fatal("terminal attribute reply was not neutralized")
	}
	if r := take(t, tap.report); !r.sixel || r.cell != image.Pt(10, 20) {
		t.Fatal("lost part of the terminal reply")
	}
	tap.until.Store(time.Now().Add(-time.Second).UnixNano())
	read("\x1b[6;18;8t")
	if len(tap.report) != 0 {
		t.Fatal("accepted a response outside the query window")
	}
	ioTTY.output.Reset()
	long := []byte(strings.Repeat("í▄", 15000))
	if n, err := tap.Write(long); err != nil || n != len(long) || !bytes.Equal(ioTTY.output.Bytes(), long) {
		t.Fatal("split UTF-8 characters on a Windows console write")
	}
}

func TestDeviceAttributesNeverMoveTheCursor(t *testing.T) {
	events := make(chan tcell.Event, 8)
	input := tcell.NewInputProcessor(events)
	var parser reportParser
	for _, s := range []string{"x\x1b[?61;4;6;", "7;22c\x1b[?1;2c\x1b[6;20;10t", "\x1b[c!"} {
		chunk := []byte(s)
		parser.feed(chunk)
		input.ScanUTF8(chunk)
	}
	// Both DA1 reports must be inert. The real Shift+Right after them
	// must still reach the editor exactly once.
	if len(events) != 3 || (<-events).(*tcell.EventKey).Rune() != 'x' ||
		(<-events).(*tcell.EventKey).Key() != tcell.KeyRight || (<-events).(*tcell.EventKey).Rune() != '!' {
		t.Fatal("terminal replies generated spurious key presses")
	}
}
