package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"syscall"
	"unicode/utf8"

	"github.com/XelaJr/WhatsCLI/internal/vault"
	"golang.org/x/sys/unix"
	"golang.org/x/term"
)

func (o options) keys(ctx context.Context, interactive bool) vault.Keys {
	opts := vault.Keys{UsePassword: o.password || o.passwordFD >= 3}
	if o.passwordFD >= 3 {
		opts.Prompt = func(bool) ([]byte, error) { return passwordFD(ctx, o.passwordFD) }
	} else if interactive && !o.json && o.cmd != "mcp" {
		opts.Prompt = func(create bool) ([]byte, error) {
			f, err := os.OpenFile("/dev/tty", os.O_RDWR, 0)
			if err != nil {
				return nil, vault.ErrPassword
			}
			defer f.Close()
			label := "Frase de paso"
			if create {
				if !opts.UsePassword {
					fmt.Fprintln(f, "El llavero no está disponible. Puedes proteger la sesión con una frase de paso.")
				}
				fmt.Fprintln(f, "Usa al menos 12 caracteres. Tendrás que escribirlos al abrir la sesión.")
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
	if fd < 3 {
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
		st := fi.Sys().(*syscall.Stat_t)
		if int(st.Uid) != os.Geteuid() || fi.Mode().Perm()&0077 != 0 {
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

// A short poll lets SIGTERM and terminal hangups restore the tty even when
// the user is still editing the hidden prompt. No input is echoed.
func readHidden(ctx context.Context, f *os.File, label string) ([]byte, error) {
	fd := int(f.Fd())
	old, err := term.MakeRaw(fd)
	if err != nil {
		return nil, vault.ErrPassword
	}
	defer term.Restore(fd, old)
	fmt.Fprint(f, label, " › ")
	defer fmt.Fprint(f, "\r\n")
	poll := []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}
	buf := make([]byte, 0, vault.MaxPasswordBytes)
	for ctx.Err() == nil {
		n, err := unix.Poll(poll, 150)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			break
		}
		if n == 0 {
			continue
		}
		var b [1]byte
		if n, err := unix.Read(fd, b[:]); err != nil || n != 1 {
			break
		}
		switch b[0] {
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
			if b[0] >= 32 {
				buf = append(buf, b[0])
			}
		}
	}
	clear(buf)
	return nil, context.Canceled
}
