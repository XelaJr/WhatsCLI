package vault

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"github.com/zalando/go-keyring"
)

func TestCanceledSetupNeverInitializesProfile(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	p := profile(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if key, err := p.Unlock(ctx, Keys{}, true); !errors.Is(err, context.Canceled) || key != [32]byte{} {
		t.Fatal("canceled setup must not unlock a profile", err)
	}
	if _, _, err := p.metadata(); !errors.Is(err, ErrEmpty) {
		t.Fatal("canceled setup created metadata", err)
	}
	if users, err := keyring.ListUsers(service); err != nil || len(users) != 0 {
		t.Fatal("canceled setup created a key", err)
	}
}

func profile(t *testing.T) *Profile {
	t.Helper()
	p, err := Open(filepath.Join(t.TempDir(), "private"), true)
	if err != nil {
		t.Fatal(err)
	}
	if err = p.Lock(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { p.Close() })
	return p
}

func TestKeyringLifecycle(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	p := profile(t)
	if _, err := p.Unlock(t.Context(), Keys{}, false); !errors.Is(err, ErrEmpty) {
		t.Fatal(err)
	}
	first, err := p.Unlock(t.Context(), Keys{}, true)
	if err != nil || first == [32]byte{} {
		t.Fatal("could not initialize", err)
	}
	meta, err := os.ReadFile(filepath.Join(p.Dir, metaName))
	if err != nil || bytes.Contains(meta, []byte(hex.EncodeToString(first[:]))) {
		t.Fatal("metadata must not contain a key")
	}
	other, err := Open(p.Dir, false)
	if err != nil {
		t.Fatal(err)
	}
	if err = other.Lock(); !errors.Is(err, ErrBusy) {
		t.Fatal("duplicate profile lock", err)
	}
	p.Close()
	if err = other.Lock(); err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	reloaded, err := other.Unlock(t.Context(), Keys{}, false)
	if err != nil || first != reloaded {
		t.Fatal("key did not persist", err)
	}
	if _, err = other.Unlock(t.Context(), Keys{UsePassword: true}, true); !errors.Is(err, ErrMode) {
		t.Fatal(err)
	}
	for _, name := range []string{"keep", dbName, dbName + "-shm", dbName + "-wal"} {
		if err = os.WriteFile(filepath.Join(p.Dir, name), []byte("fake"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err = other.Erase(); err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	files, err := os.ReadDir(p.Dir)
	if err != nil || len(files) != 1 || files[0].Name() != "keep" {
		t.Fatal("unexpected files", err)
	}
	users, err := keyring.ListUsers(service)
	if err != nil || len(users) != 0 {
		t.Fatal("secret not deleted", err)
	}
}

func TestMissingSecretNeverRekeys(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	p := profile(t)
	if _, err := p.Unlock(t.Context(), Keys{}, true); err != nil {
		t.Fatal(err)
	}
	keyring.MockInit()
	_, err := p.Unlock(t.Context(), Keys{Prompt: func(bool) ([]byte, error) { t.Fatal("must not switch key modes"); return nil, nil }}, true)
	if !errors.Is(err, ErrKeyring) {
		t.Fatal(err)
	}
}

func TestPasswordFallback(t *testing.T) {
	keyring.MockInitWithError(errors.New("no DBus"))
	defer keyring.MockRestore()
	p := profile(t)
	if _, err := p.Unlock(t.Context(), Keys{}, true); !errors.Is(err, ErrKeyring) {
		t.Fatal(err)
	}
	if _, err := p.Unlock(t.Context(), Keys{Prompt: func(bool) ([]byte, error) { return []byte("tiny"), nil }}, true); !errors.Is(err, ErrWeakPassword) {
		t.Fatal(err)
	}
	pass := "independent synthetic passphrase"
	var seen []bool
	opts := Keys{Prompt: func(create bool) ([]byte, error) { seen = append(seen, create); return []byte(pass), nil }}
	first, err := p.Unlock(t.Context(), opts, true)
	if err != nil {
		t.Fatal(err)
	}
	again, err := p.Unlock(t.Context(), opts, false)
	if err != nil || again != first || len(seen) != 2 || !seen[0] || seen[1] {
		t.Fatal("bad passphrase lifecycle", err)
	}
	pass += "!"
	different, err := p.Unlock(t.Context(), opts, false)
	if err != nil || different == first {
		t.Fatal("bad passphrase derivation", err)
	}
}

func TestUnsafeFiles(t *testing.T) {
	keyring.MockInit()
	defer keyring.MockRestore()
	p := profile(t)
	if err := os.WriteFile(p.Database(), []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Unlock(t.Context(), Keys{}, true); !errors.Is(err, ErrDamaged) {
		t.Fatal("lost metadata", err)
	}
	if err := os.Link(p.Database(), filepath.Join(p.Dir, metaName)); err != nil {
		t.Fatal(err)
	}
	if _, err := p.Unlock(t.Context(), Keys{}, true); !errors.Is(err, ErrPermissions) {
		t.Fatal("linked metadata", err)
	}
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := testutil.GrantRead(p.Dir); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(p.Dir, true); !errors.Is(err, ErrPermissions) {
		t.Fatal("unsafe profile directory", err)
	}
}

func TestRefusesSymbolicLinks(t *testing.T) {
	p := profile(t)
	if err := os.Symlink(p.Database(), filepath.Join(p.Dir, metaName)); err != nil {
		if testutil.SymlinkPrivilegeMissing(err) {
			t.Skip("symbolic links require Windows developer mode or privilege")
		}
		t.Fatal(err)
	}
	if _, err := p.Unlock(t.Context(), Keys{}, true); !errors.Is(err, ErrPermissions) {
		t.Fatal("linked metadata", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(p.Dir, link); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(link, false); !errors.Is(err, ErrPermissions) {
		t.Fatal("linked directory", err)
	}
}

func TestPasswordCountsCharacters(t *testing.T) {
	for _, pw := range []string{"☀☀☀☀", "👋👋👋", "              12345  ", "abcdefghijk", "abcdefghijkl\xff"} {
		_, err := passwordKey(func(bool) ([]byte, error) { return []byte(pw), nil }, "0123456789abcdef0123456789abcdef", true)
		if !errors.Is(err, ErrWeakPassword) {
			t.Error("short or malformed passphrase accepted")
		}
	}
}
