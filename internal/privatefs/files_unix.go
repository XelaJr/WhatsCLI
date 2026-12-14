//go:build unix

// Package privatefs checks the operating system's access controls on profile data.
package privatefs

import (
	"os"
	"path/filepath"
	"syscall"
)

func Local(path string) bool { return filepath.IsAbs(path) }

func MkdirAll(dir string) error { return os.MkdirAll(dir, 0700) }

func TempDir() (string, error) { return os.MkdirTemp("", "whatscli-demo-") }

func Directory(_ string, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.IsDir() && ok && int(st.Uid) == os.Geteuid() && fi.Mode().Perm() == 0700
}

func File(_ string, fi os.FileInfo) bool {
	st, ok := fi.Sys().(*syscall.Stat_t)
	return fi.Mode().IsRegular() && ok && int(st.Uid) == os.Geteuid() && st.Nlink == 1 && fi.Mode().Perm()&0077 == 0
}

func OpenFile(_ *os.File, fi os.FileInfo) bool { return File("", fi) }
