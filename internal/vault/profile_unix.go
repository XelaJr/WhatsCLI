//go:build unix

package vault

import (
	"errors"
	"os"

	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	"golang.org/x/sys/unix"
)

const permissionHint = "directorio de sesión inseguro, usa una carpeta propia con permisos 0700 y archivos privados"

// Lock prevents two WhatsApp connections using the same linked device, even
// if a second process used a different path to reach the directory.
func (p *Profile) Lock() error {
	if p.lock != nil {
		return ErrBusy
	}
	f, err := os.OpenFile(p.Dir, os.O_RDONLY|unix.O_DIRECTORY|unix.O_NOFOLLOW, 0)
	if err != nil {
		return ErrPath
	}
	fi, err := f.Stat()
	if err != nil || !privatefs.Directory(p.Dir, fi) {
		f.Close()
		return ErrPermissions
	}
	if err = unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return ErrBusy
		}
		return ErrPath
	}
	p.lock = f
	return nil
}

func (p *Profile) publish(temp, path string) error {
	if err := os.Rename(temp, path); err != nil {
		return err
	}
	return p.lock.Sync()
}

func (p *Profile) removeMeta(path string) error {
	if err := os.Remove(path); err != nil {
		return err
	}
	return p.lock.Sync()
}
