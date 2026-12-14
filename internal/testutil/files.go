// Package testutil constructs isolated synthetic fixtures for the native filesystems.
package testutil

import (
	"path/filepath"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/privatefs"
)

// PrivateDir makes SQLCipher sidecars use the same permissions as a real profile,
// independent of the test runner's temporary directory and inherited ACL.
func PrivateDir(t testing.TB) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "private")
	if err := privatefs.MkdirAll(path); err != nil {
		t.Fatal(err)
	}
	return path
}
