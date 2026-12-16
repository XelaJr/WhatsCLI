//go:build !windows

package clipboard

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

type helper struct {
	read, write []string
}

func helpers() []helper {
	if runtime.GOOS == "darwin" {
		return []helper{{[]string{"/usr/bin/pbpaste", "-Prefer", "txt"}, []string{"/usr/bin/pbcopy"}}}
	}
	var choices []helper
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		choices = append(choices, helper{
			[]string{"wl-paste", "--no-newline", "--type", "text"},
			[]string{"wl-copy", "--type", "text/plain;charset=utf-8"},
		})
	}
	if localX11() {
		choices = append(choices, helper{
			[]string{"xclip", "-selection", "clipboard", "-out"},
			[]string{"xclip", "-selection", "clipboard", "-in"},
		}, helper{
			[]string{"xsel", "--clipboard", "--output"},
			[]string{"xsel", "--clipboard", "--input"},
		})
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		// WSL without WSLg. Only fixed commands, never interpolate text.
		const ps = "powershell.exe"
		choices = append(choices, helper{
			[]string{ps, "-NoProfile", "-NonInteractive", "-Command",
				"[Console]::OutputEncoding = [Text.UTF8Encoding]::new($false); [Console]::Write((Get-Clipboard -Raw))"},
			[]string{ps, "-NoProfile", "-NonInteractive", "-Command",
				"[Console]::InputEncoding = [Text.UTF8Encoding]::new($false); Set-Clipboard -Value ([Console]::In.ReadToEnd())"},
		})
	}
	return choices
}

func command(ctx context.Context, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, args[0], args[1:]...)
	cmd.WaitDelay = 200 * time.Millisecond
	if runtime.GOOS == "darwin" {
		cmd.Env = append(os.Environ(), "LC_ALL=en_US.UTF-8")
	}
	return cmd
}

// Bound helper output and close the pipe when the limit is exceeded.
// Never pass a partial image or truncated text to the composer.
type limitedBuffer struct {
	buf      bytes.Buffer
	limit    int
	overflow bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if len(p) > b.limit-b.buf.Len() {
		b.overflow = true
		return 0, ErrTooLarge
	}
	return b.buf.Write(p)
}

func readHelper(ctx context.Context, args []string, limit int) ([]byte, error) {
	out := limitedBuffer{limit: limit}
	cmd := command(ctx, args)
	cmd.Stdout = &out
	err := cmd.Run()
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case out.overflow:
		return nil, ErrTooLarge
	case err != nil:
		return nil, ErrUnavailable
	default:
		return out.buf.Bytes(), nil
	}
}

func (System) Read(ctx context.Context, limit int) (string, error) {
	for _, h := range helpers() {
		out, err := readHelper(ctx, h.read, limit)
		if err != ErrUnavailable {
			return string(out), err
		}
	}
	if localX11() {
		return readX11(ctx, limit)
	}
	return "", ErrUnavailable
}

func (s System) Write(ctx context.Context, text string) error {
	for _, h := range helpers() {
		cmd := command(ctx, h.write)
		// Daemonizing helpers such as xclip must not inherit pipes that
		// keep Wait blocked. Only stdin is piped; stdout/stderr go to null.
		cmd.Stdin = strings.NewReader(text)
		if err := cmd.Run(); err == nil {
			return nil
		}
		if err := ctx.Err(); err != nil {
			return err
		}
	}
	if localX11() && s.Session != nil {
		return writeX11(ctx, s.Session, text)
	}
	return ErrUnavailable
}
