//go:build unix

package testutil

import (
	"os"

	"golang.org/x/sys/unix"
)

func Dup(f *os.File) (int, error) { return unix.Dup(int(f.Fd())) }

func GrantRead(path string) error {
	if fi, err := os.Stat(path); err == nil && fi.IsDir() {
		return os.Chmod(path, 0750)
	}
	return os.Chmod(path, 0644)
}

func SymlinkPrivilegeMissing(error) bool { return false }
