package store

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/model"
)

func testKey() (key [32]byte) {
	rand.Read(key[:])
	return key
}

func openTest(t testing.TB, path string, key [32]byte) *Store {
	t.Helper()
	s, err := Open(t.Context(), path, key)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	})
	return s
}

func testStore(t testing.TB) *Store {
	t.Helper()
	return openTest(t, filepath.Join(t.TempDir(), "inbox.db"), testKey())
}

func TestCipherRoundTrip(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "A%20B # ?_key=bad &.db")
	key := testKey()
	s := openTest(t, path, key)
	const secret = "solo-llaves-privadas-y-mensajes-de-prueba"
	if _, err := s.DB().ExecContext(ctx, `CREATE TABLE private_data(value TEXT); INSERT INTO private_data VALUES (?)`, secret); err != nil {
		t.Fatal(err)
	}
	checkFiles := func() {
		t.Helper()
		for _, suffix := range []string{"", "-wal", "-shm"} {
			file := path + suffix
			data, err := os.ReadFile(file)
			if suffix != "" && errors.Is(err, os.ErrNotExist) {
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			info, err := os.Stat(file)
			if err != nil || info.Mode().Perm() != 0600 {
				t.Fatalf("unsafe file mode for %q", suffix)
			}
			for _, disallowed := range []string{secret, "SQLite format 3", "wc_messages", hex.EncodeToString(key[:])} {
				if bytes.Contains(data, []byte(disallowed)) {
					t.Fatalf("plaintext in %q", suffix)
				}
			}
		}
	}
	checkFiles()
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	checkFiles()

	wrong := testKey()
	_, err := Open(ctx, path, wrong)
	if err == nil || strings.Contains(err.Error(), hex.EncodeToString(wrong[:])) || strings.Contains(err.Error(), path) {
		t.Fatal("wrong key accepted or leaked in error")
	}
	s = openTest(t, path, key)
	var got string
	if err := s.DB().QueryRowContext(ctx, "SELECT value FROM private_data").Scan(&got); err != nil || got != secret {
		t.Fatalf("encrypted value did not survive reopen: %v", err)
	}
}

func TestEachConnectionIsEncrypted(t *testing.T) {
	ctx := t.Context()
	s := testStore(t)
	for i := 0; i < s.DB().Stats().MaxOpenConnections; i++ {
		conn, err := s.DB().Conn(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		for pragma, want := range map[string]int{
			"cipher_status": 1, "cipher_use_hmac": 1, "cipher_plaintext_header_size": 0,
			"foreign_keys": 1, "temp_store": 2, "trusted_schema": 0, "secure_delete": 1, "synchronous": 2,
		} {
			var got int
			if err := conn.QueryRowContext(ctx, "PRAGMA "+pragma).Scan(&got); err != nil || got != want {
				t.Fatalf("connection %d, %s: %v, got %d", i, pragma, err, got)
			}
		}
		var n int
		if err := conn.QueryRowContext(ctx, "SELECT count(*) FROM wc_messages").Scan(&n); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRefusesUnsafeFiles(t *testing.T) {
	ctx := t.Context()
	dir := t.TempDir()
	path := filepath.Join(dir, "cache")
	if _, err := Open(ctx, path, [32]byte{}); !errors.Is(err, model.ErrInvalid) {
		t.Fatal("zero key accepted")
	}
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("created database with zero key")
	}
	key := testKey()
	if err := os.WriteFile(path, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, key); !errors.Is(err, errPrivate) {
		t.Fatal("accepted other-readable file")
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "linked")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, link, key); !errors.Is(err, errPrivate) {
		t.Fatal("accepted symbolic link")
	}
	if err := os.Link(path, path+"-wal"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, key); !errors.Is(err, errPrivate) {
		t.Fatal("accepted hard link")
	}
	if err := os.Remove(path + "-wal"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(link, path+"-shm"); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(ctx, path, key); !errors.Is(err, errPrivate) {
		t.Fatal("accepted linked shared memory file")
	}
}

func TestRefusesPlaintextDatabase(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "plaintext.db")
	db, err := sql.Open("sqlite3", path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(ctx, "CREATE TABLE plaintext(id INTEGER)"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(path, 0600); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(path)
	if _, err := Open(ctx, path, testKey()); !errors.Is(err, errOpen) {
		t.Fatalf("expected refusal, got %v", err)
	}
	after, _ := os.ReadFile(path)
	if !bytes.Equal(before, after) {
		t.Error("modified plaintext file")
	}
}

func TestCancelledOpen(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := Open(ctx, filepath.Join(t.TempDir(), "cancelled.db"), testKey()); !errors.Is(err, context.Canceled) {
		t.Fatal("cancelled open succeeded")
	}
}

func TestPreserveOrphanedFiles(t *testing.T) {
	for _, suffix := range []string{"-shm", "-wal", "-journal"} {
		path := filepath.Join(t.TempDir(), "cache.db")
		if err := os.WriteFile(path+suffix, []byte("orphaned"), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := Open(t.Context(), path, testKey()); !errors.Is(err, errOpen) {
			t.Fatal(err)
		}
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatal("created database over partial profile")
		}
		if raw, err := os.ReadFile(path + suffix); err != nil || string(raw) != "orphaned" {
			t.Fatal("modified orphaned sidecar")
		}
	}
}

func TestRefusesNewerProfile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "future.db")
	key := testKey()
	s := openTest(t, path, key)
	if _, err := s.DB().ExecContext(t.Context(), "PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(t.Context(), path, key); err == nil {
		t.Fatal("accepted newer schema")
	}
}
