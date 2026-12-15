package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	"github.com/XelaJr/WhatsCLI/internal/vault"
	"golang.org/x/term"
)

func (o options) keys(ctx context.Context, interactive func() bool, allowCreate bool) vault.Keys {
	if o.demo {
		return vault.Keys{}
	}
	opts := vault.Keys{UsePassword: o.password || o.passwordFD >= 3}
	if o.passwordFD >= 3 {
		opts.Prompt = func(bool) ([]byte, error) { return passwordFD(ctx, o.passwordFD) }
	} else if !o.json && o.cmd != "mcp" {
		if allowCreate && !interactive() {
			return opts
		}
		opts.Prompt = func(create bool) ([]byte, error) {
			if !allowCreate && !interactive() {
				return nil, vault.ErrPassword
			}
			f, err := os.OpenFile(consoleInput, os.O_RDWR, 0)
			if err != nil {
				return nil, vault.ErrPassword
			}
			defer f.Close()
			label := "Frase de paso"
			if create {
				if !opts.UsePassword {
					fmt.Fprintln(os.Stderr, "El llavero no está disponible. Puedes proteger la sesión con una frase de paso.")
				}
				fmt.Fprintln(os.Stderr, "Usa al menos 12 caracteres. Tendrás que escribirlos al abrir la sesión.")
				label = "Nueva frase de paso"
			}
			pass, err := readHidden(ctx, f, label)
			if err != nil || !create {
				return pass, err
			}
			check, err := readHidden(ctx, f, "Repite la frase")
			defer clear(check)
			if err != nil {
				clear(pass)
				return nil, err
			}
			if !bytes.Equal(pass, check) {
				clear(pass)
				return nil, vault.ErrMismatch
			}
			return pass, nil
		}
	}
	return opts
}

func passwordFD(ctx context.Context, fd int) ([]byte, error) {
	if fd < 3 || uintptr(fd) == os.Stdin.Fd() || uintptr(fd) == os.Stdout.Fd() || uintptr(fd) == os.Stderr.Fd() {
		return nil, vault.ErrPassword
	}
	f := os.NewFile(uintptr(fd), "whatscli-passphrase")
	if f == nil {
		return nil, vault.ErrPassword
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil, vault.ErrPassword
	}
	if fi.Mode().IsRegular() {
		if !privatefs.OpenFile(f, fi) {
			return nil, vault.ErrPermissions
		}
	} else if fi.Mode()&os.ModeNamedPipe == 0 {
		return nil, vault.ErrPassword
	}
	data, err := readBounded(ctx, f, vault.MaxPasswordBytes+3)
	if err != nil {
		clear(data)
		if err == context.DeadlineExceeded {
			return nil, err
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, vault.ErrPassword
	}
	return bytes.TrimSuffix(bytes.TrimSuffix(data, []byte("\n")), []byte("\r")), nil
}

// Keep editing and length rules identical on both consoles. The Windows
// console supplies UTF-16, which os.File decodes to UTF-8 before editing.
func readHidden(ctx context.Context, f *os.File, label string) ([]byte, error) {
	fd := int(f.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, vault.ErrPassword
	}
	defer term.Restore(fd, old)
	fmt.Fprint(os.Stderr, label, " › ")
	defer fmt.Fprint(os.Stderr, "\r\n")
	next, stop := secretReader(ctx, f)
	defer stop()
	buf := make([]byte, 0, vault.MaxPasswordBytes)
	for ctx.Err() == nil {
		b, err := next()
		if err != nil {
			break
		}
		switch b {
		case 3, 4, 27:
			clear(buf)
			return nil, context.Canceled
		case '\r', '\n':
			return buf, nil
		case 8, 127:
			if len(buf) > 0 {
				_, w := utf8.DecodeLastRune(buf)
				clear(buf[len(buf)-w:])
				buf = buf[:len(buf)-w]
			}
		case 21:
			clear(buf)
			buf = buf[:0]
		default:
			if len(buf) >= vault.MaxPasswordBytes {
				clear(buf)
				return nil, vault.ErrWeakPassword
			}
			if b >= 32 {
				buf = append(buf, b)
			}
		}
	}
	clear(buf)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, context.Canceled
}
