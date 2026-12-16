package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/app"
	"github.com/XelaJr/WhatsCLI/internal/testutil"
	"github.com/XelaJr/WhatsCLI/internal/update"
	"github.com/XelaJr/WhatsCLI/internal/vault"
)

// releases points the command at a synthetic repository and at a stand-in
// for the installed executable. It returns the path of that file.
func releases(t *testing.T, latest string, versions ...string) string {
	t.Helper()
	assets := map[string][]byte{}
	for _, version := range versions {
		name, data := testutil.ReleaseArchive(t, version, "linux", "amd64", []byte("release "+version))
		assets["v"+version+"/"+name] = data
		assets["v"+version+"/checksums.txt"] = testutil.Checksums(map[string][]byte{name: data})
	}
	server := testutil.Releases(t, latest, assets)
	target := filepath.Join(t.TempDir(), "whatscli")
	if err := os.WriteFile(target, []byte("installed"), 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("WHATSCLI_HOME", filepath.Join(t.TempDir(), "no-profile"))
	u, e := newUpdater, executable
	t.Cleanup(func() { newUpdater, executable = u, e })
	newUpdater = func() *update.Updater {
		u := update.New()
		u.Web, u.API, u.Repo, u.OS, u.Arch = server.URL, server.URL, testutil.ReleaseRepo, "linux", "amd64"
		u.Probe = func(_ context.Context, path string) (string, error) {
			data, err := os.ReadFile(path)
			return strings.TrimPrefix(string(data), "release "), err
		}
		return u
	}
	executable = func() (string, error) { return target, nil }
	return target
}

// updating runs the command as version and returns stdout and stderr.
func updating(t *testing.T, version string, interactive bool, exit int, args ...string) (string, string) {
	t.Helper()
	var out, diag bytes.Buffer
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	if actual := run(ctx, args, version, strings.NewReader(""), &out, &diag, false, interactive); actual != exit {
		t.Fatalf("%v returned %d, want %d. stdout=%q stderr=%q", args, actual, exit, out.String(), diag.String())
	}
	return out.String(), diag.String()
}

func updateJSON(t *testing.T, version string, exit int, args ...string) (r updateResult, f failure) {
	t.Helper()
	out, diag := updating(t, version, true, exit, append(args, "--json")...)
	var e struct {
		OK    bool
		Data  *updateResult
		Error *failure
	}
	if err := json.Unmarshal([]byte(out), &e); err != nil || diag != "" || strings.Count(out, "\n") != 1 || e.OK != (exit == 0) {
		t.Fatalf("expected one JSON record and a silent stderr, got %q and %q", out, diag)
	}
	if e.Data != nil {
		r = *e.Data
	}
	if e.Error != nil {
		f = *e.Error
	}
	return r, f
}

func TestUpdateArguments(t *testing.T) {
	for _, tc := range []struct {
		args    []string
		release string
		check   bool
	}{
		{args: []string{"update"}},
		{args: []string{"--update"}},
		{args: []string{"upgrade"}},
		{args: []string{"update", "--update"}},
		{args: []string{"update", "--check"}, check: true},
		{args: []string{"--update", "--check", "--json", "--timeout", "5s"}, check: true},
		{args: []string{"update", "0.2.1"}, release: "0.2.1"},
		{args: []string{"update", "--version", "v0.2.1"}, release: "v0.2.1"},
		{args: []string{"--update", "--version", "0.2.1"}, release: "0.2.1"},
		{args: []string{"--json", "update", "--version=0.2.1"}, release: "0.2.1"},
		{args: []string{"update", "v0.3.0-rc.1"}, release: "v0.3.0-rc.1"},
		{args: []string{"--update", "v0.2.1"}, release: "v0.2.1"},
		{args: []string{"upgrade", "0.2.1", "--json"}, release: "0.2.1"},
	} {
		o, err := parse(tc.args)
		if err != nil || o.cmd != "update" || o.release != tc.release || o.check != tc.check {
			t.Errorf("%v parsed as %q %q %v: %v", tc.args, o.cmd, o.release, o.check, err)
		}
	}
	for _, tc := range []struct {
		args []string
		want error
	}{
		{[]string{"update", "banana"}, errRelease},
		{[]string{"update", "--version", "banana"}, errRelease},
		{[]string{"update", "--version="}, errRelease},
		{[]string{"update", "--version=0.2.2", "0.2.3"}, errUsage},
		{[]string{"update", "--version=v0.2.1", "--check"}, errUsage},
		{[]string{"--version=v0.2.1"}, errUsage},
		{[]string{"update", "1.2"}, errRelease},
		{[]string{"update", "1.2.3+build"}, errRelease},
		{[]string{"update", "../../etc"}, errRelease},
		{[]string{"--update", "chats"}, errRelease},
		{[]string{"chats", "--update"}, errRelease},
		{[]string{"update", "0.2.1", "0.2.2"}, errUsage},
		{[]string{"update", "--check", "0.2.1"}, errUsage},
		{[]string{"update", "--demo"}, errUsage},
		{[]string{"demo", "--update"}, errRelease},
		{[]string{"demo", "update"}, errUsage},
		{[]string{"update", "--confirm"}, errUsage},
		{[]string{"update", "--timeout", "0s"}, errUsage},
		{[]string{"status", "--check"}, errUsage},
		{[]string{"--check"}, errUsage},
	} {
		if _, err := parse(tc.args); err != tc.want {
			t.Errorf("%v: %v", tc.args, err)
		}
	}
	// --version and --help keep their precedence.
	if o, err := parse([]string{"--update", "--version"}); err != nil || o.cmd != "version" {
		t.Fatal(o.cmd, err)
	}
	if o, err := parse([]string{"update", "--help"}); err != nil || o.cmd != "help" {
		t.Fatal(o.cmd, err)
	}
	if _, exit := describe(errRelease); exit != 2 {
		t.Fatal(exit)
	}
	if !strings.Contains(usage, "update --check") {
		t.Fatal("the help does not mention the command")
	}
}

func TestUpdateHelp(t *testing.T) {
	for _, args := range [][]string{{"update", "--help"}, {"--update", "-h"}, {"help", "update"}} {
		out, diag := updating(t, "1.0.0", true, 0, args...)
		if out != updateUsage || !strings.Contains(out, "update --version") || diag != "" {
			t.Errorf("%v: %q %q", args, out, diag)
		}
	}
	if out, _ := updating(t, "1.0.0", true, 0, "--help"); out != usage {
		t.Fatal("expected general help")
	}
}

func TestUpdateCheck(t *testing.T) {
	target := releases(t, "v1.4.0", "1.4.0")
	page := "/" + testutil.ReleaseRepo + "/releases/tag/v1.4.0"
	for _, tc := range []struct {
		installed string
		available bool
		text      string
	}{
		{"1.3.9", true, "Versión nueva disponible · 1.3.9 → 1.4.0\nInstálala con whatscli update\nNovedades en "},
		{"1.4.0", false, "WhatsCLI 1.4.0 · Ya tienes la última versión\n"},
		{"1.4.1-0.20261215141416-4ca66bf365a9+dirty", false, "Es posterior a la última versión publicada (1.4.0)\n"},
		{"1.4.0-rc.1", true, "Versión nueva disponible · 1.4.0-rc.1 → 1.4.0\n"},
		{"dev", true, "Esta copia no tiene número de versión (dev) · Última publicada: 1.4.0\nInstálala con whatscli update\n"},
	} {
		r, _ := updateJSON(t, tc.installed, 0, "update", "--check")
		if r.Installed != tc.installed || r.Version != "1.4.0" || r.Available != tc.available || r.Updated || r.Path != "" ||
			!strings.HasSuffix(r.URL, page) {
			t.Errorf("%s: %+v", tc.installed, r)
		}
		out, diag := updating(t, tc.installed, false, 0, "update", "--check")
		if !strings.Contains(out, tc.text) || diag != "" {
			t.Errorf("%s: %q %q", tc.installed, out, diag)
		}
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "installed" {
		t.Fatal("a check modified the executable", err)
	}
}

func TestUpdateInstalls(t *testing.T) {
	target := releases(t, "v1.4.0", "1.4.0", "1.2.0")
	read := func() string {
		data, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}

	// Already current. Nothing is downloaded or written.
	if r, _ := updateJSON(t, "1.4.0", 0, "update"); r.Updated || r.Available || read() != "installed" {
		t.Fatalf("%+v", r)
	}
	if out, _ := updating(t, "1.5.0", false, 0, "--update"); !strings.Contains(out, "posterior") || read() != "installed" {
		t.Fatal(out)
	}
	if out, _ := updating(t, "1.4.0", false, 0, "update", "v1.4.0"); out != "WhatsCLI 1.4.0 · Ya tienes esa versión\n" || read() != "installed" {
		t.Fatal(out)
	}

	r, _ := updateJSON(t, "1.3.9", 0, "update")
	if !r.Updated || r.Available || r.Installed != "1.3.9" || r.Version != "1.4.0" || r.Path != target || read() != "release 1.4.0" {
		t.Fatalf("%+v %q", r, read())
	}

	// A pinned version may be older.
	out, diag := updating(t, "1.4.0", false, 0, "update", "--version", "v1.2.0")
	want := "WhatsCLI actualizado · 1.4.0 → 1.2.0\n" +
		"Es una versión anterior. Puede que no abra un perfil que ya se usó con una posterior.\n" +
		"Novedades en "
	if !strings.HasPrefix(out, want) || diag != "" || read() != "release 1.2.0" {
		t.Fatalf("%q %q", out, diag)
	}
	if r, _ = updateJSON(t, "1.2.0", 0, "upgrade"); !r.Updated || read() != "release 1.4.0" {
		t.Fatalf("%+v", r)
	}
	// A build without a version takes the latest release.
	os.WriteFile(target, []byte("installed"), 0755)
	if out, _ = updating(t, "dev", false, 0, "update"); !strings.HasPrefix(out, "WhatsCLI actualizado · dev → 1.4.0\nNovedades en ") {
		t.Fatal(out)
	}
}

func TestUpdateRespectsOpenSession(t *testing.T) {
	target := releases(t, "v1.4.0", "1.4.0")
	dir := testutil.PrivateDir(t)
	owner, err := app.LockForUpdate(dir)
	if err != nil || owner == nil {
		t.Fatal(err)
	}
	defer owner.Close()
	if r, _ := updateJSON(t, "1.3.9", 0, "--data-dir", dir, "--update", "--check"); !r.Available || r.Updated {
		t.Fatalf("check with a busy profile: %+v", r)
	}
	if _, e := updateJSON(t, "1.3.9", 4, "--data-dir", dir, "update"); e.Code != "busy" || !strings.Contains(e.Message, "Cierra") {
		t.Fatalf("expected instructions for a busy profile: %+v", e)
	}
	if out, diag := updating(t, "1.3.9", false, 4, "--data-dir", dir, "update", "--version=v1.4.0"); out != "" || !strings.Contains(diag, "en uso") {
		t.Fatalf("pinned update: %q %q", out, diag)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "installed" {
		t.Fatal("busy profile did not prevent installation", err)
	}
	if err := owner.Close(); err != nil {
		t.Fatal(err)
	}
	// The profile stays reserved through the executable check, even
	// when installation fails. The next attempt can take the lock.
	base := newUpdater()
	newUpdater = func() *update.Updater {
		u := *base
		u.Probe = func(context.Context, string) (string, error) {
			if _, err := app.LockForUpdate(dir); !errors.Is(err, vault.ErrBusy) {
				t.Fatal("profile lock released too early", err)
			}
			return "", errors.New("probe failed")
		}
		return &u
	}
	if _, f := updateJSON(t, "1.3.9", 1, "--data-dir", dir, "update"); f.Code != "verification" {
		t.Fatal(f)
	}
	newUpdater = func() *update.Updater { return base }
	if r, _ := updateJSON(t, "1.3.9", 0, "--data-dir", dir, "--update"); !r.Updated {
		t.Fatal("did not install after the session closed")
	}
	if files, err := os.ReadDir(dir); err != nil || len(files) != 0 {
		t.Fatal("installation changed the profile", files, err)
	}
}

func TestUpdateProgress(t *testing.T) {
	releases(t, "v1.4.0", "1.4.0")
	out, diag := updating(t, "1.3.9", true, 0, "update")
	if !strings.HasPrefix(out, "WhatsCLI actualizado · 1.3.9 → 1.4.0\n") {
		t.Fatal(out)
	}
	// One line, rewritten in place and erased before the result.
	for _, stage := range []string{"\rBuscando la última versión…", "\rDescargando WhatsCLI 1.4.0", "\rVerificando e instalando WhatsCLI 1.4.0…"} {
		if !strings.Contains(diag, stage) {
			t.Errorf("missing %q in %q", stage, diag)
		}
	}
	if strings.ContainsAny(diag, "\n\x1b") || !strings.HasSuffix(diag, " \r") {
		t.Fatalf("%q", diag)
	}
	lines := strings.Split(strings.TrimSuffix(diag, "\r"), "\r")
	for i := 2; i < len(lines); i++ {
		if len([]rune(lines[i])) < len([]rune(strings.TrimRight(lines[i-1], " "))) {
			t.Fatalf("line %q does not cover %q", lines[i], lines[i-1])
		}
	}
	// A failure also leaves a clean line for its message.
	if _, diag = updating(t, "1.3.9", true, 1, "update", "7.7.7"); !strings.HasSuffix(diag, "\rwhatscli · no existe la versión 7.7.7, consulta las publicadas en "+
		newUpdater().Web+"/"+testutil.ReleaseRepo+"/releases\n") {
		t.Fatalf("%q", diag)
	}

	var m meter
	m.show("silent")
	m.progress("silent", 1, 2)
	m.clear()
	if megabytes(0) != "0,0" || megabytes(10140079) != "9,7" || megabytes(3<<29) != "1536,0" {
		t.Fatal(megabytes(10140079))
	}
}

func TestUpdateFailures(t *testing.T) {
	target := releases(t, "v1.4.0", "1.4.0")
	for _, tc := range []struct {
		args []string
		exit int
		code string
	}{
		{[]string{"update", "7.7.7"}, 1, "not_found"},
		{[]string{"update", "banana"}, 2, "usage"},
		{[]string{"update", "--check", "--timeout", "1ns"}, 4, "timeout"},
	} {
		if _, f := updateJSON(t, "1.3.9", tc.exit, tc.args...); f.Code != tc.code || f.Message == "" {
			t.Errorf("%v: %+v", tc.args, f)
		}
	}
	// The installed executable reports a version that the archive does not.
	server := newUpdater()
	newUpdater = func() *update.Updater {
		u := *server
		u.Probe = func(context.Context, string) (string, error) { return "0.0.0", nil }
		return &u
	}
	if _, f := updateJSON(t, "1.3.9", 1, "update"); f.Code != "verification" {
		t.Fatalf("%+v", f)
	}
	newUpdater = func() *update.Updater {
		u := *server
		u.Web, u.API = "http://127.0.0.1:1", "http://127.0.0.1:1"
		return &u
	}
	if _, f := updateJSON(t, "1.3.9", 4, "update"); f.Code != "network" {
		t.Fatalf("%+v", f)
	}
	if _, f := updateJSON(t, "1.3.9", 4, "update", "--check"); f.Code != "network" {
		t.Fatalf("%+v", f)
	}
	if data, err := os.ReadFile(target); err != nil || string(data) != "installed" {
		t.Fatal("a failed update modified the executable", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(target)); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}

	for kind, want := range map[update.Kind]int{update.Network: 4, update.Denied: 5, update.Missing: 1, update.Corrupt: 1, update.Failed: 1} {
		f, exit := describe(&update.Error{Kind: kind})
		if exit != want || f.Code == "" || f.Code == "internal" {
			t.Errorf("%v: %d %+v", kind, exit, f)
		}
	}
}
