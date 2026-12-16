package clipboard

import (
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
