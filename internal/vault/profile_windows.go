package vault

import (
	"errors"
	"os"
	"path/filepath"

	"github.com/XelaJr/WhatsCLI/internal/privatefs"
	"golang.org/x/sys/windows"
)

const permissionHint = "perfil inseguro, usa una carpeta privada en un disco local con permisos de Windows y sin enlaces"

// An exclusive, delete-on-close file locks the actual directory, even when
// reached through an alias. CREATE_NEW never removes a pre-existing object.
// Windows closes the handle on process exit, including abrupt termination.
func (p *Profile) Lock() error {
	if p.lock != nil {
		return ErrBusy
	}
	fi, err := os.Lstat(p.Dir)
	if err != nil || !privatefs.Directory(p.Dir, fi) {
		return ErrPermissions
	}
	path := filepath.Join(p.Dir, ".whatscli.lock")
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return ErrPath
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) ||
			errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return ErrBusy
		}
		return ErrPath
	}
	p.lock = os.NewFile(uintptr(h), path)
	return nil
}

// FlushFileBuffers does not sync directories. Flush the temp file before
// publishing, and request a write-through rename without replacing a vault.
func (p *Profile) publish(temp, path string) error {
	from, err := windows.UTF16PtrFromString(temp)
	if err != nil {
		return err
	}
	to, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return err
	}
	return windows.MoveFileEx(from, to, windows.MOVEFILE_WRITE_THROUGH)
}

func (p *Profile) removeMeta(path string) error { return os.Remove(path) }
