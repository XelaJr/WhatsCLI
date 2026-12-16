package update

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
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

func prepare(string, string) error { return nil }

// Windows does not let a running executable be overwritten or deleted, but
// it can be renamed. The previous file stays beside the new one until no
// process uses it, and RemoveReplaced or Tidy delete it later.
func replace(staged, target string) error {
	old := target + oldSuffix
	if err := os.Remove(old); err != nil && !errors.Is(err, fs.ErrNotExist) {
		// An even older version is still running from that file.
		old = fmt.Sprintf("%s.%d%s", target, time.Now().UnixNano(), oldSuffix)
	}
	if err := patiently(func() error { return os.Rename(target, old) }); err != nil {
		return err
	}
	if err := patiently(func() error { return os.Rename(staged, target) }); err != nil {
		if patiently(func() error { return os.Rename(old, target) }) != nil {
			return &Error{Failed, fmt.Sprintf("la actualización quedó a medias, renombra %s a whatscli.exe o vuelve a ejecutar el instalador", old)}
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
	return len(name) > len(target) && strings.EqualFold(name[:len(target)], target) && name[len(target)] == '.' &&
		strings.HasSuffix(name, oldSuffix)
}

// RemoveReplaced deletes the executable that the last update left behind,
// once no process is running it.
func RemoveReplaced() {
	if target, err := os.Executable(); err == nil {
		os.Remove(target + oldSuffix)
	}
}
