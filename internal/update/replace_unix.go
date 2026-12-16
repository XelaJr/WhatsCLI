//go:build unix

package update

import (
	"errors"
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/unix"
)

const stagePattern = stagePrefix + "*"

func readOnly(err error) bool { return errors.Is(err, syscall.EROFS) }

func elevate() string {
	if os.Geteuid() == 0 {
		return ""
	}
	return ", repite el comando con sudo"
}

// Different profiles may share an executable. Lock its inode for the
// download and recheck the directory entry immediately before the rename.
func lockExecutable(target string) (*os.File, error) {
	f, err := os.Open(target)
	if err != nil {
		return nil, err
	}
	if err := unix.Flock(int(f.Fd()), unix.LOCK_EX|unix.LOCK_NB); err != nil {
		f.Close()
		if errors.Is(err, unix.EWOULDBLOCK) {
			return nil, errUpdating
		}
		return nil, err
	}
	return f, nil
}

// Keep the staged file private while probing it, particularly under sudo.
// Restore the previous permissions and ownership only after the check.
func replace(staged, target string, original os.FileInfo) error {
	if err := os.Chmod(staged, original.Mode().Perm()|0100); err != nil {
		return err
	}
	if st, ok := original.Sys().(*syscall.Stat_t); ok && os.Geteuid() == 0 {
		if err := os.Chown(staged, int(st.Uid), int(st.Gid)); err != nil {
			return err
		}
	}
	// A rename is atomic. Existing processes retain the previous inode.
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
