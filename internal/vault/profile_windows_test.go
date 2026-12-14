package vault

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/zalando/go-keyring"
)

func TestWindowsProfileLocation(t *testing.T) {
	base := t.TempDir()
	t.Setenv("WHATSCLI_HOME", "")
	t.Setenv("LOCALAPPDATA", base)
	t.Setenv("APPDATA", filepath.Join(base, "roaming"))
	dir, err := DefaultDir()
	if err != nil || dir != filepath.Join(base, "WhatsCLI", "profile") {
		t.Fatal("unexpected default profile", dir, err)
	}
	custom := filepath.Join(base, "Perfil privado ñ")
	t.Setenv("WHATSCLI_HOME", custom)
	if dir, err = DefaultDir(); err != nil || dir != custom {
		t.Fatal("override ignored", err)
	}
	for _, path := range []string{`\\example.invalid\share\profile`, `\\.\pipe\name`, custom + ":ads"} {
		if _, err = Open(path, false); !errors.Is(err, ErrPermissions) {
			t.Fatal("unexpected profile path accepted", err)
		}
	}
}

func TestWindowsProfileLockAndJunction(t *testing.T) {
	p := profile(t)
	other, err := Open(strings.ToUpper(p.Dir), false)
	if err != nil || !errors.Is(other.Lock(), ErrBusy) {
		t.Fatal("same directory was not locked across case changes", err)
	}
	if err = p.Close(); err != nil {
		t.Fatal(err)
	}
	// Unlike a symbolic link, a local NTFS junction needs no developer mode.
	cmd := exec.Command("cmd.exe", "/d", "/c", "mklink", "/J", "alias", "private")
	cmd.Dir = filepath.Dir(p.Dir)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("creating test junction: %s (%v)", out, err)
	}
	if _, err = Open(filepath.Join(cmd.Dir, "alias"), false); !errors.Is(err, ErrPermissions) {
		t.Fatal("junction accepted as profile", err)
	}
	if files, err := os.ReadDir(p.Dir); err != nil || len(files) != 0 {
		t.Fatal("lock was not removed", err)
	}
}

// This opt-in integration check only ever requests the newly generated ID.
// It does not enumerate, read or delete any other credential.
func TestWindowsCredentialManager(t *testing.T) {
	if os.Getenv("WHATSCLI_TEST_CREDENTIAL_MANAGER") != "1" {
		t.Skip("set WHATSCLI_TEST_CREDENTIAL_MANAGER=1 to test an isolated Windows credential")
	}
	p := profile(t)
	first, err := p.Unlock(t.Context(), Keys{}, true)
	if err != nil {
		t.Fatal(err)
	}
	defer clear(first[:])
	mode, id, err := p.metadata()
	if err != nil || mode != ringMode {
		t.Fatal("expected a keyring profile", err)
	}
	deleted := false
	defer func() {
		if !deleted {
			_ = keyring.Delete(service, id)
		}
	}()
	if err := p.Close(); err != nil {
		t.Fatal(err)
	}
	if err := p.Lock(); err != nil {
		t.Fatal(err)
	}
	second, err := p.Unlock(t.Context(), Keys{}, false)
	defer clear(second[:])
	if err != nil || first != second {
		t.Fatal("Windows credential did not survive reopen", err)
	}
	if err := p.Erase(); err != nil {
		t.Fatal(err)
	}
	if _, err := keyring.Get(service, id); !errors.Is(err, keyring.ErrNotFound) {
		t.Fatal("Windows credential was not deleted", err)
	}
	deleted = true
}
