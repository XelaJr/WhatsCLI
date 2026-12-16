package update

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/XelaJr/WhatsCLI/internal/testutil"
)

const (
	versionEnv = "WHATSCLI_TEST_VERSION"
	updateEnv  = "WHATSCLI_TEST_UPDATE_FROM"
)

// The test binary stands in for a published executable, and for an
// installed copy that updates itself.
func TestMain(m *testing.M) {
	if version := os.Getenv(versionEnv); version != "" && len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(version)
		os.Exit(0)
	}
	if from := os.Getenv(updateEnv); from != "" {
		os.Exit(updateItself(from))
	}
	os.Exit(m.Run())
}

func updateItself(from string) int {
	u := New()
	u.Web, u.API, u.Repo = from, from, testutil.ReleaseRepo
	target, err := Executable()
	if err == nil {
		var r Release
		if r, err = u.Latest(context.Background()); err == nil {
			err = u.Install(context.Background(), r, target, nil)
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	return 0
}

func executableName() string {
	if runtime.GOOS == "windows" {
		return "whatscli.exe"
	}
	return "whatscli"
}

// fixture is a directory with an installed executable and a release server.
type fixture struct {
	*Updater
	target string
	probed []string
}

const installed = "the installed executable"

func newFixture(t *testing.T, latest string, assets map[string][]byte) *fixture {
	t.Helper()
	f := &fixture{Updater: New(), target: filepath.Join(t.TempDir(), executableName())}
	if err := os.WriteFile(f.target, []byte(installed), 0750); err != nil {
		t.Fatal(err)
	}
	server := testutil.Releases(t, latest, assets)
	f.Web, f.API, f.Repo = server.URL, server.URL, testutil.ReleaseRepo
	f.OS, f.Arch = "linux", "amd64"
	f.Probe = func(_ context.Context, path string) (string, error) {
		f.probed = append(f.probed, path)
		data, err := os.ReadFile(path)
		return strings.TrimPrefix(string(data), "release "), err
	}
	return f
}

// published returns the assets of a release whose executable reports version.
func published(t *testing.T, version, goos string) map[string][]byte {
	t.Helper()
	name, data := testutil.ReleaseArchive(t, version, goos, "amd64", []byte("release "+version))
	return map[string][]byte{
		"v" + version + "/" + name:       data,
		"v" + version + "/checksums.txt": testutil.Checksums(map[string][]byte{name: data, "LICENSE": []byte("text")}),
	}
}

func (f *fixture) install(t *testing.T, version string) error {
	t.Helper()
	r, ok := f.Pinned(version)
	if !ok {
		t.Fatal("invalid version", version)
	}
	return f.Install(t.Context(), r, f.target, nil)
}

// unchanged fails unless the failed update left the directory as it was.
func (f *fixture) unchanged(t *testing.T) {
	t.Helper()
	if data, err := os.ReadFile(f.target); err != nil || string(data) != installed {
		t.Fatal("a failed update modified the installed executable", err)
	}
	if entries, err := os.ReadDir(filepath.Dir(f.target)); err != nil || len(entries) != 1 {
		t.Fatal("a failed update left files behind", entries, err)
	}
}

func kind(err error) Kind {
	var e *Error
	if errors.As(err, &e) {
		return e.Kind
	}
	return 0
}

func TestLatest(t *testing.T) {
	f := newFixture(t, "v1.4.0", nil)
	r, err := f.Latest(t.Context())
	if err != nil || r.Name != "1.4.0" || r.Version != (Version{1, 4, 0, ""}) ||
		r.Page != f.Web+"/"+testutil.ReleaseRepo+"/releases/tag/v1.4.0" {
		t.Fatal(r, err)
	}
	// Neither a pre-release nor an unexpected tag is ever offered.
	for _, tag := range []string{"v1.5.0-rc.1", "1.4.0", "nightly", "v1.4", "v1.4.0/../x"} {
		f = newFixture(t, tag, nil)
		if r, err = f.Latest(t.Context()); kind(err) != Network {
			t.Fatal(tag, r, err)
		}
	}
	f = newFixture(t, "", nil)
	if _, err = f.Latest(t.Context()); kind(err) != Missing {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err = f.Latest(ctx); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestCheckOnlyRequestsLatestRedirect(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodHead || r.URL.Path != "/"+testutil.ReleaseRepo+"/releases/latest" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, "/"+testutil.ReleaseRepo+"/releases/tag/v1.2.3", http.StatusFound)
	}))
	defer server.Close()
	u := New()
	u.Web, u.API, u.Repo = server.URL, server.URL, testutil.ReleaseRepo
	if r, err := u.Latest(t.Context()); err != nil || r.Name != "1.2.3" {
		t.Fatal(r, err)
	}
}

func TestLatestFallsBackToAPI(t *testing.T) {
	var pages, api atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/"+testutil.ReleaseRepo+"/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		pages.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	})
	mux.HandleFunc("/repos/"+testutil.ReleaseRepo+"/releases/latest", func(w http.ResponseWriter, _ *http.Request) {
		api.Add(1)
		fmt.Fprint(w, `{"tag_name":"v2.0.1","name":"ignored"}`)
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	u := New()
	u.Web, u.API, u.Repo = server.URL, server.URL, testutil.ReleaseRepo
	if r, err := u.Latest(t.Context()); err != nil || r.Name != "2.0.1" || pages.Load() != 1 || api.Load() != 1 {
		t.Fatal(r, err, pages.Load(), api.Load())
	}
	// Without either source the first failure is reported.
	server.Close()
	if _, err := u.Latest(t.Context()); kind(err) != Network {
		t.Fatal(err)
	}
}

func TestInstall(t *testing.T) {
	for _, goos := range []string{"linux", "darwin", "windows"} {
		f := newFixture(t, "", published(t, "1.4.0", goos))
		f.OS = goos
		var steps [][2]int64
		r, _ := f.Pinned("v1.4.0")
		err := f.Install(t.Context(), r, f.target, func(done, total int64) { steps = append(steps, [2]int64{done, total}) })
		if err != nil {
			t.Fatal(goos, err)
		}
		if data, err := os.ReadFile(f.target); err != nil || string(data) != "release 1.4.0" {
			t.Fatal(goos, string(data), err)
		}
		if entries, _ := os.ReadDir(filepath.Dir(f.target)); len(entries) != 1 && runtime.GOOS != "windows" {
			t.Fatal("staging files were left behind", entries)
		}
		// The staged file was started from the directory of the executable.
		if len(f.probed) != 1 || filepath.Dir(f.probed[0]) != filepath.Dir(f.target) {
			t.Fatal(f.probed)
		}
		last := steps[len(steps)-1]
		if len(steps) < 2 || last[0] != last[1] || steps[0][1] != last[1] {
			t.Fatal("progress did not reach the announced size", steps)
		}
		if fi, err := os.Stat(f.target); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0750 {
			t.Fatal("permissions of the installed executable were not kept", fi.Mode(), err)
		}
	}
}

func TestInstallRefusals(t *testing.T) {
	good := published(t, "1.4.0", "linux")
	archive := "v1.4.0/whatscli_1.4.0_linux_amd64.tar.gz"
	with := func(change func(assets map[string][]byte)) map[string][]byte {
		assets := map[string][]byte{}
		for name, data := range good {
			assets[name] = data
		}
		change(assets)
		return assets
	}
	pack := func(entries ...tar.Header) []byte {
		var out bytes.Buffer
		packed := gzip.NewWriter(&out)
		files := tar.NewWriter(packed)
		for _, h := range entries {
			body := "release 1.4.0"
			if h.Typeflag != tar.TypeReg {
				body = ""
			}
			h.Size, h.Mode = int64(len(body)), 0755
			if files.WriteHeader(&h) != nil {
				t.Fatal("header")
			}
			files.Write([]byte(body))
		}
		files.Close()
		packed.Close()
		return out.Bytes()
	}
	repack := func(entries ...tar.Header) map[string][]byte {
		return with(func(assets map[string][]byte) {
			assets[archive] = pack(entries...)
			assets["v1.4.0/checksums.txt"] = testutil.Checksums(map[string][]byte{filepath.Base(archive): assets[archive]})
		})
	}
	for _, tc := range []struct {
		name    string
		assets  map[string][]byte
		version string
		arch    string
		probe   string
		want    Kind
		message string
	}{
		{name: "unknown version", assets: good, version: "1.9.9", want: Missing, message: "no existe la versión 1.9.9"},
		{name: "no build for this system", assets: good, arch: "riscv64", want: Missing, message: "linux/riscv64"},
		{name: "archive missing from the release", assets: with(func(a map[string][]byte) { delete(a, archive) }), want: Network},
		{name: "tampered archive", assets: with(func(a map[string][]byte) { a[archive] = append([]byte{}, a[archive]...); a[archive][40] ^= 1 }), want: Corrupt, message: "SHA-256"},
		{name: "malformed checksum", assets: with(func(a map[string][]byte) {
			a["v1.4.0/checksums.txt"] = []byte("zz  whatscli_1.4.0_linux_amd64.tar.gz\n" + strings.Repeat("0", 200) + "  whatscli_1.4.0_linux_amd64.tar.gz\n")
		}), want: Corrupt},
		{name: "duplicate checksum", assets: with(func(a map[string][]byte) {
			a["v1.4.0/checksums.txt"] = bytes.Repeat(a["v1.4.0/checksums.txt"], 2)
		}), want: Corrupt},
		{name: "not an archive", assets: with(func(a map[string][]byte) {
			a[archive] = []byte("<html>")
			a["v1.4.0/checksums.txt"] = testutil.Checksums(map[string][]byte{filepath.Base(archive): a[archive]})
		}), want: Corrupt},
		{name: "archive without the executable", assets: repack(tar.Header{Name: "README.md", Typeflag: tar.TypeReg}), want: Corrupt},
		{name: "executable in a subdirectory", assets: repack(tar.Header{Name: "bin/whatscli", Typeflag: tar.TypeReg}), want: Corrupt},
		{name: "parent directory", assets: repack(tar.Header{Name: "dir/../whatscli", Typeflag: tar.TypeReg}), want: Corrupt},
		{name: "symbolic link", assets: repack(tar.Header{Name: "whatscli", Typeflag: tar.TypeSymlink, Linkname: "/bin/sh"}), want: Corrupt},
		{name: "reports another version", assets: good, probe: "1.3.0", want: Corrupt, message: "comprobación de arranque"},
	} {
		f := newFixture(t, "", tc.assets)
		if tc.arch != "" {
			f.Arch = tc.arch
		}
		if tc.probe != "" {
			f.Probe = func(context.Context, string) (string, error) { return tc.probe, nil }
		}
		version := "1.4.0"
		if tc.version != "" {
			version = tc.version
		}
		err := f.install(t, version)
		if kind(err) != tc.want || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: %v", tc.name, err)
		}
		f.unchanged(t)
	}

	// A relative entry name is the same file.
	f := newFixture(t, "", repack(tar.Header{Name: "./whatscli", Typeflag: tar.TypeReg}))
	if err := f.install(t, "1.4.0"); err != nil {
		t.Fatal(err)
	}

	f = newFixture(t, "", good)
	f.Probe = func(context.Context, string) (string, error) { return "", errors.New("exec format error") }
	if err := f.install(t, "1.4.0"); kind(err) != Corrupt {
		t.Fatal(err)
	}
	f.unchanged(t)

	ctx, cancel := context.WithCancel(t.Context())
	f.Probe = func(context.Context, string) (string, error) { cancel(); return "1.4.0", nil }
	r, _ := f.Pinned("1.4.0")
	if err := f.Install(ctx, r, f.target, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	f.unchanged(t)
}

func TestDownloadFailures(t *testing.T) {
	good := published(t, "1.4.0", "linux")
	sums := good["v1.4.0/checksums.txt"]
	archive := good["v1.4.0/whatscli_1.4.0_linux_amd64.tar.gz"]
	release := make(chan struct{})
	defer close(release)
	for _, tc := range []struct {
		name    string
		serve   http.HandlerFunc
		message string
	}{
		{"server error", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusBadGateway) }, "respuesta esperada"},
		{"larger than any release", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(maxArchive+1))
		}, "respuesta esperada"},
		{"connection cut", func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
			w.Write(archive[:len(archive)/2])
		}, "no se pudo conectar"},
		{"stalled", func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Length", fmt.Sprint(len(archive)))
			w.Write(archive[:len(archive)/2])
			w.(http.Flusher).Flush()
			select {
			case <-r.Context().Done():
			case <-release:
			}
		}, "se detuvo"},
		{"redirect to plain HTTP", nil, "no se pudo conectar"},
	} {
		mux := http.NewServeMux()
		mux.HandleFunc("/"+testutil.ReleaseRepo+"/releases/download/v1.4.0/checksums.txt", func(w http.ResponseWriter, _ *http.Request) { w.Write(sums) })
		f := newFixture(t, "", nil)
		f.Stall = 200 * time.Millisecond
		var server *httptest.Server
		if tc.serve != nil {
			mux.HandleFunc("/"+testutil.ReleaseRepo+"/releases/download/v1.4.0/whatscli_1.4.0_linux_amd64.tar.gz", tc.serve)
			server = httptest.NewServer(mux)
		} else {
			plain := testutil.Releases(t, "", good)
			mux.HandleFunc("/"+testutil.ReleaseRepo+"/releases/download/v1.4.0/whatscli_1.4.0_linux_amd64.tar.gz", func(w http.ResponseWriter, r *http.Request) {
				http.Redirect(w, r, plain.URL+r.URL.Path, http.StatusFound)
			})
			server = httptest.NewTLSServer(mux)
			f.Client = server.Client()
		}
		f.Web = server.URL
		err := f.install(t, "1.4.0")
		server.Close()
		if kind(err) != Network || !strings.Contains(err.Error(), tc.message) {
			t.Errorf("%s: %v", tc.name, err)
		}
		f.unchanged(t)
	}
}

func TestInstallNeedsAWritableDirectory(t *testing.T) {
	if runtime.GOOS == "windows" || os.Geteuid() == 0 {
		t.Skip("needs a directory that the test cannot write to")
	}
	f := newFixture(t, "", published(t, "1.4.0", "linux"))
	dir := filepath.Dir(f.target)
	if err := os.Chmod(dir, 0500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0700)
	err := f.install(t, "1.4.0")
	if kind(err) != Denied || !strings.Contains(err.Error(), dir) || !strings.Contains(err.Error(), "sudo") {
		t.Fatal(err)
	}
	f.unchanged(t)
}

func TestConcurrentUpdate(t *testing.T) {
	f := newFixture(t, "", published(t, "1.4.0", "linux"))
	lock, err := lockExecutable(f.target)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if err := f.install(t, "1.4.0"); !errors.Is(err, errUpdating) {
		t.Fatalf("concurrent update: %v", err)
	}
	if err := lock.Close(); err != nil {
		t.Fatal(err)
	}
	f.unchanged(t)
	if err := f.install(t, "1.4.0"); err != nil {
		t.Fatal("update lock not released", err)
	}
}

func TestRefuseChangedExecutable(t *testing.T) {
	for _, installedChanged := range []bool{false, true} {
		f := newFixture(t, "", published(t, "1.4.0", "linux"))
		var changed string
		f.Probe = func(_ context.Context, path string) (string, error) {
			if installedChanged {
				path = f.target
			}
			changed = path
			if err := os.Rename(path, path+".moved"); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("another program"), 0700); err != nil {
				t.Fatal(err)
			}
			return "1.4.0", nil
		}
		want, code := installed, Corrupt
		if installedChanged {
			want, code = "another program", Busy
		}
		if err := f.install(t, "1.4.0"); kind(err) != code {
			t.Fatalf("changed file: %v", err)
		}
		if data, err := os.ReadFile(f.target); string(data) != want || err != nil {
			t.Fatalf("unexpected replacement: %q, %v", data, err)
		}
		if data, err := os.ReadFile(changed); string(data) != "another program" || err != nil {
			t.Fatalf("cleanup touched another program's file: %q, %v", data, err)
		}
	}
}

func TestTidy(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, executableName())
	old := time.Now().Add(-2 * time.Hour)
	for name, stale := range map[string]bool{
		executableName(): true, stagePrefix + "1": true, stagePrefix + "2.exe": true, stagePrefix + "3": false,
		"notes.old": true, "whatscli-other": true, stagePrefix + "notes": true,
		executableName() + ".old": true, executableName() + ".backup.old": true,
	} {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0600); err != nil {
			t.Fatal(err)
		}
		if stale {
			if err := os.Chtimes(path, old, old); err != nil {
				t.Fatal(err)
			}
		}
	}
	// The file that Windows could not delete while it was running.
	parked := []string{executableName() + stagePrefix + "1765878000.old"}
	for _, name := range append(parked, executableName()+".old.txt") {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0600); err != nil {
			t.Fatal(err)
		}
	}
	// A directory is never removed, whatever its name.
	if err := os.Mkdir(filepath.Join(dir, stagePrefix+"dir"), 0700); err != nil {
		t.Fatal(err)
	}
	os.Chtimes(filepath.Join(dir, stagePrefix+"dir"), old, old)
	tidy(target, true)
	var left []string
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		left = append(left, entry.Name())
	}
	want := []string{stagePrefix + "3", stagePrefix + "dir", "notes.old", executableName(), executableName() + ".old.txt", "whatscli-other"}
	want = append(want, executableName()+".old", executableName()+".backup.old", stagePrefix+"notes")
	if runtime.GOOS != "windows" {
		// Elsewhere a rename frees the old file, and these names are not ours.
		want = append(want, parked...)
	}
	slices.Sort(want)
	if !slices.Equal(left, want) {
		t.Fatal(left)
	}
	tidy(filepath.Join(dir, "missing", "whatscli"), true)
}

// An installed copy of this test binary replaces itself while it runs,
// which is the case that differs most between systems.
func TestReplacesTheRunningExecutable(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	binary, err := os.ReadFile(self)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	target := filepath.Join(dir, executableName())
	if err = os.WriteFile(target, binary, 0700); err != nil {
		t.Fatal(err)
	}
	before, err := binaryInfo(target)
	if err != nil {
		t.Fatal(err)
	}
	name, archive := testutil.ReleaseArchive(t, "9.9.9", runtime.GOOS, runtime.GOARCH, binary)
	server := testutil.Releases(t, "v9.9.9", map[string][]byte{
		"v9.9.9/" + name:       archive,
		"v9.9.9/checksums.txt": testutil.Checksums(map[string][]byte{name: archive}),
	})

	cmd := exec.Command(target)
	cmd.Env = append(os.Environ(), updateEnv+"="+server.URL, versionEnv+"=9.9.9")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("%v: %s", err, out)
	}
	after, err := os.Stat(target)
	if err != nil || os.SameFile(before, after) {
		t.Fatal("the executable was not replaced", err)
	}
	if fi, err := os.Stat(target); err != nil || runtime.GOOS != "windows" && fi.Mode().Perm() != 0700 {
		t.Fatal(fi.Mode(), err)
	}
	cmd = exec.Command(target, "--version")
	cmd.Env = append(os.Environ(), versionEnv+"=9.9.9")
	if out, err := cmd.Output(); err != nil || strings.TrimSpace(string(out)) != "9.9.9" {
		t.Fatalf("the new executable does not start: %v %q", err, out)
	}
	// Only Windows keeps the previous file, and only until it is free. A
	// scanner may hold it for a moment after the process has exited.
	var entries []os.DirEntry
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(100 * time.Millisecond) {
		tidy(target, true)
		if entries, err = os.ReadDir(dir); err != nil || len(entries) == 1 || time.Now().After(deadline) {
			break
		}
	}
	if err != nil || len(entries) != 1 {
		t.Fatal("files were left beside the executable", entries, err)
	}
}
