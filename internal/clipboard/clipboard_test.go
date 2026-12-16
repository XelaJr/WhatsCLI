package clipboard

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func TestRemoteSessionsNeverUseDesktop(t *testing.T) {
	t.Setenv("DISPLAY", ":10")
	t.Setenv("WAYLAND_DISPLAY", "wayland-7")
	for _, key := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "MOSH_CONNECTION"} {
		t.Setenv(key, "remote")
		if Local() {
			t.Fatalf("local clipboard enabled under %s", key)
		}
		t.Setenv(key, "")
	}
	if !Local() {
		t.Fatal("local session not detected")
	}
}

// Opt in only on a disposable desktop. Never inspect a developer's clipboard
// or overwrite it in the normal test suite.
func TestDesktopClipboardRoundTrip(t *testing.T) {
	if os.Getenv("WHATSCLI_TEST_DISPOSABLE_CLIPBOARD") != "1" {
		t.Skip("requires a disposable desktop")
	}
	if !Local() {
		t.Fatal("not a local session")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	c := System{Session: t.Context()}
	for _, want := range []string{"año e\u0301\n世界 🌧️ 👩🏽‍💻\n", "otro texto", strings.Repeat("x", 16384)} {
		if err := c.Write(ctx, want); err != nil {
			t.Fatal(err)
		}
		got, err := c.Read(ctx, 16384)
		if err != nil || strings.ReplaceAll(got, "\r\n", "\n") != want {
			t.Fatalf("clipboard mismatch, bytes %d vs %d, err %v", len(got), len(want), err)
		}
		if _, err := c.Read(ctx, 4); !errors.Is(err, ErrTooLarge) {
			t.Fatalf("read above limit: %v", err)
		}
	}
}
