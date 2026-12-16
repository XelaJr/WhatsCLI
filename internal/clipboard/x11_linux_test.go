package clipboard

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/jezek/xgb/xproto"
)

// Test both directions against independent selection owners. This test
// intentionally writes to CLIPBOARD, so only run it on a disposable X server.
func TestX11ClipboardInterop(t *testing.T) {
	if os.Getenv("WHATSCLI_TEST_DISPOSABLE_CLIPBOARD") != "1" || !Local() || !localX11() {
		t.Skip("requires a disposable X server")
	}
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Run("unresponsive owner", func(t *testing.T) {
		x, err := openX11()
		if err != nil {
			t.Fatal(err)
		}
		defer x.conn.Close()
		if err := xproto.SetSelectionOwnerChecked(x.conn, x.win, x.clipboard, xproto.TimeCurrentTime).Check(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
		defer cancel()
		if _, err := readX11(ctx, 1024); !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("read from a non-responding selection: %v", err)
		}
	})
	for _, h := range helpers() {
		t.Run(h.read[0], func(t *testing.T) {
			if _, err := exec.LookPath(h.read[0]); err != nil {
				t.Skip("clipboard helper unavailable")
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			want := strings.Repeat("línea 🌐\n", 1300)
			if err := writeX11(ctx, t.Context(), want); err != nil {
				t.Fatal(err)
			}
			out, err := command(ctx, h.read).Output()
			if err != nil || string(out) != want {
				t.Fatalf("helper received %d of %d bytes: %v", len(out), len(want), err)
			}
			want = "é" + want
			write := command(ctx, h.write)
			write.Stdin = strings.NewReader(want)
			if err := write.Run(); err != nil {
				t.Fatal(err)
			}
			got, err := readX11(ctx, len(want))
			if err != nil || got != want {
				t.Fatalf("native read received %d of %d bytes: %v", len(got), len(want), err)
			}
			if _, err := readX11(ctx, len(want)-1); !errors.Is(err, ErrTooLarge) {
				t.Fatalf("native read above limit: %v", err)
			}
		})
	}
}

// Exercise multi-request X properties in both directions. xclip uses INCR
// to deliver images above the X server's normal request size.
func TestX11ImageInterop(t *testing.T) {
	if os.Getenv("WHATSCLI_TEST_DISPOSABLE_CLIPBOARD") != "1" || !Local() || !localX11() {
		t.Skip("requires a disposable X server")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	want := bytes.Repeat(clipboardPNG(t), 12000)
	if err := writeImageX11(ctx, t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if _, err := readX11(ctx, 8192); !errors.Is(err, ErrNoText) {
		t.Fatalf("image served as text: %v", err)
	}
	if data, err := readImageX11(ctx, len(want)); err != nil || !bytes.Equal(data, want) {
		t.Fatalf("native read %d of %d bytes: %v", len(data), len(want), err)
	}
	if _, err := exec.LookPath("xclip"); err != nil {
		return
	}
	out, err := command(ctx, []string{"xclip", "-selection", "clipboard", "-out", "-target", "image/png"}).Output()
	if err != nil || !bytes.Equal(out, want) {
		t.Fatalf("xclip read %d of %d bytes: %v", len(out), len(want), err)
	}
	write := command(ctx, []string{"xclip", "-selection", "clipboard", "-in", "-target", "image/png"})
	write.Stdin = bytes.NewReader(want)
	if err := write.Run(); err != nil {
		t.Fatal(err)
	}
	if data, err := readImageX11(ctx, len(want)); err != nil || !bytes.Equal(data, want) {
		t.Fatalf("received %d of %d bytes from xclip: %v", len(data), len(want), err)
	}
	if data, err := readImageX11(ctx, len(want)-1); !errors.Is(err, ErrTooLarge) || data != nil {
		t.Fatalf("oversized image returned %d bytes: %v", len(data), err)
	}
	// Negotiate even if xclip offers a single non-PNG format.
	write = command(ctx, []string{"xclip", "-selection", "clipboard", "-in", "-target", "image/jpeg"})
	write.Stdin = bytes.NewReader(want)
	if err := write.Run(); err != nil {
		t.Fatal(err)
	}
	if data, err := readImageX11(ctx, len(want)); err != nil || !bytes.Equal(data, want) {
		t.Fatalf("failed to negotiate JPEG with xclip: %v", err)
	}
}
