package clipboard

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"

	_ "golang.org/x/image/bmp"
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
	if _, err := c.ReadImage(ctx, 8192); !errors.Is(err, ErrNoImage) {
		t.Fatalf("read a stale image after copying text: %v", err)
	}
	if err := c.WriteImage(ctx, clipboardPNG(t)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ReadImage(ctx, 8); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("image read above limit: %v", err)
	}
	data, err := c.ReadImage(ctx, 8192)
	if err != nil {
		t.Fatal(err)
	}
	got, _, err := image.Decode(bytes.NewReader(data))
	if err != nil || got.Bounds().Size() != image.Pt(9, 7) || color.RGBAModel.Convert(got.At(4, 5)) != (color.RGBA{96, 175, 20, 255}) {
		t.Fatalf("pixels did not round-trip: %v", err)
	}
}

func clipboardPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 9, 7))
	for y := range 7 {
		for x := range 9 {
			img.SetRGBA(x, y, color.RGBA{R: uint8(24 * x), G: uint8(35 * y), B: uint8(y * x), A: 255})
		}
	}
	var out bytes.Buffer
	if err := png.Encode(&out, img); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}
