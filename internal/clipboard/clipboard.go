// Package clipboard transfers plain text and images to the local desktop only on request.
// The TUI handles the terminal protocol separately, including remote sessions.
package clipboard

import (
	"context"
	"errors"
	"os"
	"runtime"
	"strings"
)

var (
	ErrUnavailable = errors.New("desktop clipboard unavailable")
	ErrTooLarge    = errors.New("clipboard data too large")
	ErrNoText      = errors.New("clipboard has no text")
	ErrNoImage     = errors.New("clipboard has no supported image")
)

// Session bounds X11 ownership when no standalone clipboard helper exists.
// Other desktops don't need to retain any application state after a copy.
type System struct{ Session context.Context }

// Local never targets a remote machine's desktop or a forwarded X server.
func Local() bool {
	for _, key := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "MOSH_CONNECTION"} {
		if os.Getenv(key) != "" {
			return false
		}
	}
	return runtime.GOOS == "windows" || runtime.GOOS == "darwin" ||
		os.Getenv("WAYLAND_DISPLAY") != "" || localX11() || os.Getenv("WSL_DISTRO_NAME") != ""
}

func localX11() bool {
	d := os.Getenv("DISPLAY")
	return strings.HasPrefix(d, ":") || strings.HasPrefix(d, "unix:")
}
