// Package photowindow displays one decoded picture in a local desktop window.
// It runs another copy of this executable so Cocoa can own its main thread.
// The child receives only bounded RGBA pixels over an anonymous pipe.
package photowindow

import (
	"context"
	"encoding/binary"
	"image"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

// No filename, address, message, metadata or user input goes in the command.
const Argument = "--internal-photo-window"

const (
	Closed    = 0
	Failed    = 1
	Mask      = 10
	Previous  = 11
	Next      = 12
	HideMedia = 13
	Copy      = 14
)

func Local() bool {
	for _, key := range []string{"SSH_CONNECTION", "SSH_CLIENT", "SSH_TTY", "MOSH_CONNECTION"} {
		if os.Getenv(key) != "" {
			return false
		}
	}
	switch runtime.GOOS {
	case "windows", "darwin":
		return true
	case "linux":
		// X11 or XWayland. Never display on a forwarded or remote X server.
		display := os.Getenv("DISPLAY")
		return strings.HasPrefix(display, ":") || strings.HasPrefix(display, "unix:")
	}
	return false
}

func valid(w, h int) bool {
	return w > 0 && h > 0 && w <= 8192 && h <= 8192 && w*h <= 12<<20
}

func Show(ctx context.Context, pic *image.RGBA, actual bool) int {
	if !Local() || pic == nil || !valid(pic.Rect.Dx(), pic.Rect.Dy()) {
		return Failed
	}
	exe, err := os.Executable()
	if err != nil {
		return Failed
	}
	cmd := exec.CommandContext(ctx, exe, Argument)
	pipe, err := cmd.StdinPipe()
	if err != nil {
		return Failed
	}
	defer pipe.Close()
	ready, err := cmd.StdoutPipe()
	if err != nil {
		return Failed
	}
	defer ready.Close()
	if err := cmd.Start(); err != nil {
		return Failed
	}
	// A desktop session might be present but unable to create a window.
	// Fall back to the terminal if the first frame never reaches the driver.
	timeout := time.AfterFunc(10*time.Second, func() { _ = cmd.Process.Kill() })
	var header [9]byte
	binary.LittleEndian.PutUint32(header[:4], uint32(pic.Rect.Dx()))
	binary.LittleEndian.PutUint32(header[4:], uint32(pic.Rect.Dy()))
	if actual {
		header[8] = 1
	}
	_, err = pipe.Write(header[:])
	if err == nil {
		rowBytes := pic.Rect.Dx() * 4
		if pic.Stride == rowBytes {
			_, err = pipe.Write(pic.Pix[:pic.Rect.Dy()*pic.Stride])
		} else {
			for y := 0; y < pic.Rect.Dy() && err == nil; y++ {
				_, err = pipe.Write(pic.Pix[y*pic.Stride : y*pic.Stride+rowBytes])
			}
		}
	}
	var ack [1]byte
	if err == nil {
		_, err = io.ReadFull(ready, ack[:])
	}
	timeout.Stop()
	if err != nil || ack[0] != 1 {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return Failed
	}
	// Keep the write end open until the window closes. An abrupt parent
	// exit closes the reader too, so no orphan can keep showing the image.
	if err := cmd.Wait(); err != nil {
		if exit, ok := err.(*exec.ExitError); ok {
			switch code := exit.ExitCode(); code {
			case Mask, Previous, Next, HideMedia, Copy:
				return code
			}
		}
		return Failed
	}
	return Closed
}

func readPixels(r io.Reader) (*image.RGBA, bool) {
	var header [9]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return nil, false
	}
	w := int(binary.LittleEndian.Uint32(header[:4]))
	h := int(binary.LittleEndian.Uint32(header[4:]))
	if !valid(w, h) || header[8] > 1 {
		return nil, false
	}
	pic := image.NewRGBA(image.Rect(0, 0, w, h))
	if _, err := io.ReadFull(r, pic.Pix); err != nil {
		return nil, false
	}
	return pic, header[8] == 1
}

func Run() int {
	info, err := os.Stdin.Stat()
	out, outErr := os.Stdout.Stat()
	if err != nil || outErr != nil || info.Mode()&os.ModeNamedPipe == 0 ||
		out.Mode()&os.ModeNamedPipe == 0 || !Local() {
		return Failed
	}
	pic, actual := readPixels(os.Stdin)
	if pic == nil {
		return Failed
	}
	go func() {
		var end [1]byte
		_, _ = os.Stdin.Read(end[:])
		os.Exit(Closed)
	}()
	return display(pic, actual)
}
