//go:build !windows && (!darwin || !cgo)

package clipboard

import (
	"bytes"
	"context"
	"os"
)

// Ask the active clipboard for types before requesting bytes. A valid list
// with no image (e.g. a text copy) must not pull a stale image from another
// desktop. Only request known image types, never HTML, URLs or file paths.
var imageTypes = [...]string{"image/png", "image/jpeg", "image/webp", "image/jpg", "image/bmp"}

func readOfferedImage(ctx context.Context, args []string, types []byte, limit int) ([]byte, error) {
	for _, mime := range imageTypes {
		for line := range bytes.Lines(types) {
			if string(bytes.TrimSpace(line)) == mime {
				return readHelper(ctx, append(args, mime), limit)
			}
		}
	}
	return nil, ErrNoImage
}

func (System) ReadImage(ctx context.Context, limit int) ([]byte, error) {
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		types, err := readHelper(ctx, []string{"wl-paste", "--list-types"}, 64<<10)
		if err == nil {
			return readOfferedImage(ctx, []string{"wl-paste", "--no-newline", "--type"}, types, limit)
		}
		if err != ErrUnavailable {
			return nil, err
		}
	}
	if localX11() {
		args := []string{"xclip", "-selection", "clipboard", "-out", "-target"}
		types, err := readHelper(ctx, append(args, "TARGETS"), 64<<10)
		if err == nil {
			return readOfferedImage(ctx, args, types, limit)
		}
		if err != ErrUnavailable {
			return nil, err
		}
		data, err := readImageX11(ctx, limit)
		if err != ErrUnavailable {
			return data, err
		}
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		data, err := readHelper(ctx, powershellImage(readWindowsImage), limit)
		if err == nil && len(data) == 0 {
			return nil, ErrNoImage
		}
		return data, err
	}
	return nil, ErrUnavailable
}

func (s System) WriteImage(ctx context.Context, png []byte) error {
	if len(png) == 0 {
		return ErrNoImage
	}
	write := func(args ...string) error {
		cmd := command(ctx, args)
		cmd.Stdin = bytes.NewReader(png)
		if err := cmd.Run(); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return ErrUnavailable
		}
		return nil
	}
	if os.Getenv("WAYLAND_DISPLAY") != "" {
		if err := write("wl-copy", "--type", "image/png"); err != ErrUnavailable {
			return err
		}
	}
	if localX11() {
		if err := write("xclip", "-selection", "clipboard", "-in", "-target", "image/png"); err != ErrUnavailable {
			return err
		}
		if s.Session != nil {
			if err := writeImageX11(ctx, s.Session, png); err != ErrUnavailable {
				return err
			}
		}
	}
	if os.Getenv("WSL_DISTRO_NAME") != "" {
		return write(powershellImage(writeWindowsImage)...)
	}
	return ErrUnavailable
}

// WSL without a desktop bridge. Keep pixels in binary pipes and scripts
// constant. SetImage persists a copy after the helper exits.
func powershellImage(script string) []string {
	return []string{"powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command",
		"$ErrorActionPreference='Stop'; Add-Type -AssemblyName System.Windows.Forms,System.Drawing; " + script}
}

const readWindowsImage = `
$i = [Windows.Forms.Clipboard]::GetImage()
if ($null -ne $i) {
    if ($i.Width -gt 8192 -or $i.Height -gt 8192 -or $i.Width * $i.Height -gt 12582912) { exit 1 }
    $m = [IO.MemoryStream]::new()
    $i.Save($m, [Drawing.Imaging.ImageFormat]::Png)
    $m.WriteTo([Console]::OpenStandardOutput())
}`

const writeWindowsImage = `
$m = [IO.MemoryStream]::new()
[Console]::OpenStandardInput().CopyTo($m)
$m.Position = 0
$i = [Drawing.Image]::FromStream($m)
[Windows.Forms.Clipboard]::SetImage($i)`
