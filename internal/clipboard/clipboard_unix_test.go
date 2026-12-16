//go:build !windows

package clipboard

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func fakeHelper(t *testing.T, dir, name, script string) {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, name), []byte("#!/bin/sh\nset -eu\n"+script+"\n"), 0700); err != nil {
		t.Fatal(err)
	}
}

func isolatedDesktop(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "darwin" {
		t.Skip("pbcopy and pbpaste have fixed paths")
	}
	dir := t.TempDir()
	t.Setenv("DISPLAY", ":invalid")
	t.Setenv("WAYLAND_DISPLAY", "wayland-10")
	t.Setenv("WSL_DISTRO_NAME", "")
	t.Setenv("PATH", dir)
	return dir
}

func TestHelpersPlainTextAndBoundedRead(t *testing.T) {
	dir := isolatedDesktop(t)
	t.Setenv("OUT", filepath.Join(dir, "text"))
	fakeHelper(t, dir, "wl-copy", `test "$#" = 2 && test "$1" = "--type" && test "$2" = "text/plain;charset=utf-8" || exit 1
/bin/cat > "$OUT"`)
	fakeHelper(t, dir, "wl-paste", `test "$*" = "--no-newline --type text" || exit 1
/bin/cat "$OUT"`)
	ctx := t.Context()
	c := System{}
	for _, text := range []string{"--delete", "a\n¡Qué tal! 👋\n", "$(exit 1) ' \"&\n\n", strings.Repeat("b", 16384)} {
		if err := c.Write(ctx, text); err != nil {
			t.Fatal(err)
		}
		if got, err := c.Read(ctx, len(text)); err != nil || got != text {
			t.Fatalf("plain text did not round-trip: %v", err)
		}
		if got, err := c.Read(ctx, len(text)-1); got != "" || !errors.Is(err, ErrTooLarge) {
			t.Fatalf("oversize returned %d bytes: %v", len(got), err)
		}
	}
}

func TestDesktopFallbackAndTimeout(t *testing.T) {
	dir := isolatedDesktop(t)
	c := System{}
	if _, err := c.Read(t.Context(), 8); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("missing tools: %v", err)
	}
	fakeHelper(t, dir, "wl-paste", "printf 'ignored'; exit 1")
	fakeHelper(t, dir, "xclip", `test "$*" = "-selection clipboard -out" || exit 1
printf 'X11'`)
	if got, err := c.Read(t.Context(), 8); err != nil || got != "X11" {
		t.Fatalf("fallback read %q: %v", got, err)
	}
	t.Setenv("DISPLAY", "server:10")
	if _, err := c.Read(t.Context(), 8); !errors.Is(err, ErrUnavailable) {
		t.Fatalf("used a remote X session: %v", err)
	}
	fakeHelper(t, dir, "wl-paste", "exec /bin/sleep 10")
	ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	if _, err := c.Read(ctx, 8); !errors.Is(err, context.DeadlineExceeded) || time.Since(start) > time.Second {
		t.Fatalf("helper did not stop on timeout: %v", err)
	}
}

func TestWSLUsesFixedCommandsAndUTF8Pipes(t *testing.T) {
	dir := isolatedDesktop(t)
	t.Setenv("DISPLAY", "")
	t.Setenv("WAYLAND_DISPLAY", "")
	t.Setenv("WSL_DISTRO_NAME", "test")
	t.Setenv("OUT", filepath.Join(dir, "text"))
	fakeHelper(t, dir, "powershell.exe", `test "$#" = 4 && test "$1 $2 $3" = "-NoProfile -NonInteractive -Command" || exit 1
case "$4" in
    *InputEncoding*UTF8Encoding*Set-Clipboard*ReadToEnd*) /bin/cat > "$OUT" ;;
    *OutputEncoding*UTF8Encoding*Get-Clipboard*) /bin/cat "$OUT" ;;
    *) exit 2 ;;
esac`)
	const want = "¡Hola, 世界!\n$HOME ' \" ` $(exit 1)\n"
	c := System{}
	if err := c.Write(t.Context(), want); err != nil {
		t.Fatal(err)
	}
	if got, err := c.Read(t.Context(), len(want)); err != nil || got != want {
		t.Fatalf("WSL clipboard read failed: %v", err)
	}
}
