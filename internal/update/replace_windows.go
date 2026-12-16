package update

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"golang.org/x/sys/windows"
)

const (
	// A staged file needs the extension to be started for its check.
	stagePattern = stagePrefix + "*.exe"
	oldSuffix    = ".old"
)

func readOnly(error) bool { return false }

func elevate() string { return ", abre la terminal como administrador y repite el comando" }

// Holding the executable open could prevent renaming it. Use a separate
// exclusive handle that Windows cleans up even on abrupt process exit.
func lockExecutable(target string) (*os.File, error) {
	path := target + ".whatscli-update.lock"
	name, err := windows.UTF16PtrFromString(path)
	if err != nil {
		return nil, err
	}
	h, err := windows.CreateFile(name, windows.GENERIC_READ|windows.GENERIC_WRITE, 0, nil, windows.CREATE_NEW,
		windows.FILE_ATTRIBUTE_TEMPORARY|windows.FILE_FLAG_DELETE_ON_CLOSE|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if errors.Is(err, windows.ERROR_FILE_EXISTS) || errors.Is(err, windows.ERROR_ALREADY_EXISTS) || errors.Is(err, windows.ERROR_SHARING_VIOLATION) {
		return nil, errUpdating
	}
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(h), path), nil
}

// Never overwrite a backup or a file installed by another program.
func move(from, to string) error {
	src, err := windows.UTF16PtrFromString(from)
	if err != nil {
		return err
	}
	dst, err := windows.UTF16PtrFromString(to)
	if err != nil {
		return err
	}
	return patiently(func() error { return windows.MoveFile(src, dst) })
}

// An in-use executable can be renamed, but may not be deleted. Reuse
// the unique staging suffix and leave user-created .old backups alone.
func replace(staged, target string, _ os.FileInfo) error {
	old := target + strings.TrimSuffix(filepath.Base(staged), ".exe") + oldSuffix
	if err := move(target, old); err != nil {
		return err
	}
	if err := move(staged, target); err != nil {
		if move(old, target) != nil {
			return &Error{Failed, fmt.Sprintf("la actualización quedó a medias, recupera el ejecutable anterior de %s o vuelve a ejecutar el instalador", old)}
		}
		return err
	}
	if os.Remove(old) != nil {
		if name, err := windows.UTF16PtrFromString(old); err == nil {
			_ = windows.SetFileAttributes(name, windows.FILE_ATTRIBUTE_HIDDEN)
		}
	}
	return nil
}

// patiently retries while a scanner or an indexer briefly holds a new file.
func patiently(rename func() error) (err error) {
	for attempt := 0; attempt < 20; attempt++ {
		err = rename()
		if !errors.Is(err, windows.ERROR_SHARING_VIOLATION) && !errors.Is(err, windows.ERROR_ACCESS_DENIED) &&
			!errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			return err
		}
		time.Sleep(100 * time.Millisecond)
	}
	return err
}

func replaced(target, name string) bool {
	if len(name) <= len(target) || !strings.EqualFold(name[:len(target)], target) {
		return false
	}
	suffix, ok := strings.CutSuffix(name[len(target):], oldSuffix)
	return ok && stageName(suffix)
}

func RemoveReplaced() {
	if target, err := Executable(); err == nil {
		tidy(target, false)
	}
}
