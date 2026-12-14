// Package vault keeps the SQLCipher key separate from local WhatsApp data.
// All operations on a profile (except connecting to an existing owner) run
// under an exclusive lock on its directory, including first-time setup.
package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	dbName   = "session.db"
	metaName = "vault"
)

var (
	ErrBusy        = errors.New("ya hay una sesión abierta, ciérrala o iníciala con --share")
	ErrEmpty       = errors.New("no hay sesión, abre whatscli para vincular el teléfono")
	ErrPermissions = errors.New("directorio de sesión inseguro, usa una carpeta propia con permisos 0700 y archivos privados")
	ErrDamaged     = errors.New("perfil incompleto o incompatible, se ha conservado sin cambios")
	ErrPath        = errors.New("no se pudo acceder al directorio de sesión")
)

func DefaultDir() (string, error) {
	if dir := os.Getenv("WHATSCLI_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	if runtime.GOOS == "darwin" {
		dir, err := os.UserConfigDir()
		if err != nil {
			return "", ErrPath
		}
		return filepath.Join(dir, "WhatsCLI"), nil
	}
	base := os.Getenv("XDG_DATA_HOME")
	if !filepath.IsAbs(base) {
		home, err := os.UserHomeDir()
		if err != nil || !filepath.IsAbs(home) {
			return "", ErrPath
		}
		base = filepath.Join(home, ".local", "share")
	}
	return filepath.Join(base, "whatscli"), nil
}

type Profile struct {
	Dir  string
	lock *os.File
}

func (p *Profile) Database() string { return filepath.Join(p.Dir, dbName) }
func (p *Profile) Socket() string   { return filepath.Join(p.Dir, "local.sock") }

// Open will never silently chmod an existing directory supplied by a user.
func Open(dir string, create bool) (*Profile, error) {
	if dir == "" {
		return nil, ErrPath
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return nil, ErrPath
	}
	if create {
		if err = os.MkdirAll(dir, 0700); err != nil {
			return nil, ErrPath
		}
	}
	fi, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, ErrEmpty
	}
	if err != nil {
		return nil, ErrPath
	}
	if !fi.IsDir() || !owned(fi) || fi.Mode().Perm() != 0700 {
		return nil, ErrPermissions
	}
	return &Profile{Dir: dir}, nil
}

func owned(fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && int(st.Uid) == os.Geteuid()
}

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
	if err != nil || !owned(fi) || fi.Mode().Perm() != 0700 {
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

func (p *Profile) Close() error {
	if p.lock == nil {
		return nil
	}
	f := p.lock
	p.lock = nil
	return f.Close()
}

func privateFile(path string) (bool, error) {
	fi, err := os.Lstat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, ErrPath
	}
	if !fi.Mode().IsRegular() || !owned(fi) || fi.Mode().Perm()&0077 != 0 || fi.Sys().(*syscall.Stat_t).Nlink != 1 {
		return false, ErrPermissions
	}
	return true, nil
}

func (p *Profile) writeMeta(data []byte) error {
	f, err := os.CreateTemp(p.Dir, ".vault-")
	if err != nil {
		return ErrPath
	}
	defer os.Remove(f.Name())
	_, err = f.Write(data)
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil || os.Rename(f.Name(), filepath.Join(p.Dir, metaName)) != nil || p.lock.Sync() != nil {
		return ErrPath
	}
	return nil
}
