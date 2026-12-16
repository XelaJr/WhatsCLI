//go:build unix

package update

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"
)

const stagePattern = stagePrefix + "*"

func readOnly(err error) bool { return errors.Is(err, syscall.EROFS) }

func elevate() string {
	if os.Geteuid() == 0 {
		return ""
	}
	return ", repite el comando con sudo"
}

// prepare gives the staged file the permissions of the executable it will
// replace. With sudo it also keeps the owner, so that a later update from
// the user's own account still works.
func prepare(staged, target string) error {
	mode := os.FileMode(0755)
	if fi, err := os.Stat(target); err == nil {
		mode = fi.Mode().Perm() | 0100
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
			_ = os.Chown(staged, int(st.Uid), int(st.Gid))
		}
	}
	return os.Chmod(staged, mode)
}

// A rename is atomic. Processes that are running the previous executable
// keep it until they exit.
func replace(staged, target string) error {
	if err := os.Rename(staged, target); err != nil {
		return err
	}
	if dir, err := os.Open(filepath.Dir(target)); err == nil {
		_ = dir.Sync()
		dir.Close()
	}
	return nil
}

func replaced(string, string) bool { return false }

// RemoveReplaced has nothing to do where a rename frees the old file.
func RemoveReplaced() {}
