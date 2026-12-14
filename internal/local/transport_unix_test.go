//go:build unix

package local

import (
	"os"
	"testing"
)

func checkEndpoint(t *testing.T, path string) {
	t.Helper()
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0600 {
		t.Fatal("socket permissions", err)
	}
}

func TestRejectUnexpectedPaths(t *testing.T) {
	ctx := t.Context()
	path := socket(t)
	if err := os.WriteFile(path, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := Listen(ctx, path, &stub{}, false); err != ErrSocket {
		t.Fatal("socket replaced ordinary file")
	}
	if data, _ := os.ReadFile(path); string(data) != "preserve" {
		t.Fatal("regular file modified")
	}
}
