// Package vault keeps the SQLCipher key separate from local WhatsApp data.
// All operations on a profile (except connecting to an existing owner) run
// under an exclusive lock on its directory, including first-time setup.
package vault

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"

	"github.com/XelaJr/WhatsCLI/internal/privatefs"
)

const (
	dbName   = "session.db"
	metaName = "vault"
)

var (
	ErrBusy        = errors.New("ya hay una sesión abierta, ciérrala o iníciala con --share")
	ErrEmpty       = errors.New("no hay sesión, abre whatscli para vincular el teléfono")
	ErrPermissions = errors.New(permissionHint)
	ErrDamaged     = errors.New("perfil incompleto o incompatible, se ha conservado sin cambios")
	ErrPath        = errors.New("no se pudo acceder al directorio de sesión")
)

func DefaultDir() (string, error) {
	if dir := os.Getenv("WHATSCLI_HOME"); dir != "" {
		return filepath.Abs(dir)
	}
	if runtime.GOOS == "windows" {
		base, err := os.UserCacheDir() // %LOCALAPPDATA%, never the roaming profile.
		if err != nil || !filepath.IsAbs(base) {
			return "", ErrPath
		}
		return filepath.Join(base, "WhatsCLI", "profile"), nil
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
	if !privatefs.Local(dir) {
		return nil, ErrPermissions
	}
	if create {
		if err = privatefs.MkdirAll(dir); err != nil {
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
	if !privatefs.Directory(dir, fi) {
		return nil, ErrPermissions
	}
	return &Profile{Dir: dir}, nil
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
	if !privatefs.File(path, fi) {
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
	if err != nil || p.publish(f.Name(), filepath.Join(p.Dir, metaName)) != nil {
		return ErrPath
	}
	return nil
}
