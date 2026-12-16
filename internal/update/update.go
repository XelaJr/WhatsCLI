// Package update replaces the running executable with a published release.
//
// Nothing here runs unless the user asks for it. WhatsCLI never looks for
// new versions by itself. A release is fetched over HTTPS from GitHub,
// checked against the SHA-256 list published with it and started once
// before it takes the place of the current executable. Until that last
// step the installed version stays untouched.
package update

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

const (
	maxText     = 1 << 20   // checksums.txt and the API fallback
	maxArchive  = 128 << 20 // ten times a release archive of 2026
	maxBinary   = 512 << 20
	stagePrefix = ".whatscli-update-"
)

// Kind tells the caller how to report a failure.
type Kind int

const (
	Network Kind = iota + 1 // GitHub could not be reached or did not answer as expected
	Missing                 // no such release, or none for this system
	Corrupt                 // the download failed a check
	Denied                  // the executable's directory is not writable
	Failed                  // the executable could not be replaced
)

// Error carries a curated message. It never includes text received from
// the network.
type Error struct {
	Kind Kind
	text string
}

func (e *Error) Error() string { return e.text }

var (
	errNetwork     = &Error{Network, "no se pudo conectar con GitHub, comprueba la conexión y vuelve a intentarlo"}
	errCertificate = &Error{Network, "no se pudo verificar la conexión segura con GitHub, revisa la fecha del equipo y el proxy"}
	errStalled     = &Error{Network, "la descarga se detuvo, comprueba la conexión y vuelve a intentarlo"}
	errUnavailable = &Error{Network, "GitHub no devolvió la respuesta esperada, vuelve a intentarlo en unos minutos"}
	errNoReleases  = &Error{Missing, "todavía no hay ninguna versión publicada"}
	errChecksum    = &Error{Corrupt, "la descarga no coincide con la suma SHA-256 publicada, la versión instalada no ha cambiado"}
	errArchive     = &Error{Corrupt, "el paquete descargado no contiene el ejecutable esperado, la versión instalada no ha cambiado"}
	errProbe       = &Error{Corrupt, "el ejecutable descargado no superó la comprobación de arranque, la versión instalada no ha cambiado"}
	errLocate      = &Error{Failed, "no se pudo localizar el ejecutable de whatscli"}

	// errAbsent is an HTTP 404. Its meaning depends on the request.
	errAbsent = errors.New("not found")
)

// Updater reaches one repository of releases. New returns the only
// configuration used outside tests.
type Updater struct {
	// Web serves the release pages and the downloads. API is consulted for
	// the latest release only if Web does not answer as expected.
	Web, API, Repo string
	OS, Arch       string
	Client         *http.Client
	// Stall bounds every wait for the next bytes of a response.
	Stall time.Duration
	// Probe starts a staged executable and returns the version it reports.
	Probe func(ctx context.Context, path string) (string, error)
}

func New() *Updater {
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.ResponseHeaderTimeout = 30 * time.Second
	return &Updater{
		Web: "https://github.com", API: "https://api.github.com", Repo: "XelaJr/WhatsCLI",
		OS: runtime.GOOS, Arch: runtime.GOARCH,
		Client: &http.Client{Transport: transport}, Stall: 30 * time.Second, Probe: probe,
	}
}

// Release is a published version that can be installed.
type Release struct {
	Version Version
	Name    string // as published, without the leading v
	Page    string
}

// Valid reports whether name could be the version of a release.
func Valid(name string) bool {
	_, ok := Parse(name)
	return ok && !strings.Contains(name, "+")
}

// Pinned describes a release chosen by the user. It does not check that the
// release exists. Install reports that.
func (u *Updater) Pinned(name string) (Release, bool) {
	if !Valid(name) {
		return Release{}, false
	}
	name = strings.TrimPrefix(name, "v")
	v, _ := Parse(name)
	return Release{v, name, u.Web + "/" + u.Repo + "/releases/tag/v" + name}, true
}

// Latest returns the newest stable release. Pre-releases are never offered.
func (u *Updater) Latest(ctx context.Context) (Release, error) {
	tag, err := u.latestPage(ctx)
	if err != nil && ctx.Err() == nil && err != errNoReleases {
		// The page redirect needs no API quota. Keep its error if the
		// API cannot answer either.
		if fallback, apiErr := u.latestAPI(ctx); apiErr == nil || apiErr == errNoReleases {
			tag, err = fallback, apiErr
		}
	}
	if err != nil {
		return Release{}, err
	}
	r, ok := u.Pinned(tag)
	if !ok || !strings.HasPrefix(tag, "v") || !r.Version.Stable() {
		return Release{}, errUnavailable
	}
	return r, nil
}

// The latest release page redirects to the page of its tag.
func (u *Updater) latestPage(ctx context.Context) (string, error) {
	resp, err := u.do(ctx, http.MethodHead, u.Web+"/"+u.Repo+"/releases/latest")
	if err != nil {
		return "", err
	}
	resp.Body.Close()
	path := strings.TrimSuffix(resp.Request.URL.Path, "/")
	if resp.StatusCode != http.StatusOK {
		return "", errUnavailable
	}
	if i := strings.LastIndex(path, "/releases/tag/"); i >= 0 {
		return path[i+len("/releases/tag/"):], nil
	}
	if strings.HasSuffix(path, "/releases") {
		return "", errNoReleases
	}
	return "", errUnavailable
}

func (u *Updater) latestAPI(ctx context.Context) (string, error) {
	data, err := u.get(ctx, u.API+"/repos/"+u.Repo+"/releases/latest", maxText, nil)
	if err == errAbsent {
		return "", errNoReleases
	}
	if err != nil {
		return "", err
	}
	var release struct {
		Tag string `json:"tag_name"`
	}
	if json.Unmarshal(data, &release) != nil || release.Tag == "" {
		return "", errUnavailable
	}
	return release.Tag, nil
}

// Install downloads r, verifies it and puts it in place of target. The
// progress callback receives the bytes of the archive read so far and its
// size, or -1 if the server did not announce one. Both are equal once the
// download is complete and the checks begin.
func (u *Updater) Install(ctx context.Context, r Release, target string, progress func(done, total int64)) error {
	dir := filepath.Dir(target)
	base := u.Web + "/" + u.Repo + "/releases/download/v" + r.Name + "/"
	archive := "whatscli_" + r.Name + "_" + u.OS + "_" + u.Arch + ".tar.gz"
	if u.OS == "windows" {
		archive = strings.TrimSuffix(archive, ".tar.gz") + ".zip"
	}
	sums, err := u.get(ctx, base+"checksums.txt", maxText, nil)
	if err == errAbsent {
		return &Error{Missing, fmt.Sprintf("no existe la versión %s, consulta las publicadas en %s/%s/releases", r.Name, u.Web, u.Repo)}
	}
	if err != nil {
		return err
	}
	want, ok := checksum(sums, archive)
	if !ok {
		return &Error{Missing, fmt.Sprintf("la versión %s no incluye un ejecutable para %s/%s, compila el código fuente en este equipo", r.Name, u.OS, u.Arch)}
	}

	// Fail on a read-only directory before the long download.
	staged, err := os.CreateTemp(dir, stagePattern)
	if err != nil {
		return fileError(err, dir)
	}
	path := staged.Name()
	defer os.Remove(path)
	defer staged.Close()

	data, err := u.get(ctx, base+archive, maxArchive, progress)
	if err == errAbsent {
		return errUnavailable
	}
	if err != nil {
		return err
	}
	if progress != nil {
		progress(int64(len(data)), int64(len(data)))
	}
	if sha256.Sum256(data) != want {
		return errChecksum
	}
	out := &sink{w: staged}
	if err = extract(data, u.OS == "windows", out); out.err != nil {
		return fileError(out.err, dir)
	} else if err != nil {
		return err
	}
	if err = staged.Sync(); err == nil {
		err = staged.Close()
	}
	if err == nil {
		err = prepare(path, target)
	}
	if err != nil {
		return fileError(err, dir)
	}

	got, err := u.Probe(ctx, path)
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if err != nil || got != r.Name {
		return errProbe
	}
	if err = replace(path, target); err != nil {
		var known *Error
		if errors.As(err, &known) {
			return err
		}
		return fileError(err, dir)
	}
	return nil
}

// Executable resolves the file an update has to replace.
func Executable() (string, error) {
	path, err := os.Executable()
	if err == nil {
		path, err = filepath.EvalSymlinks(path)
	}
	if err != nil {
		return "", errLocate
	}
	return path, nil
}

// Tidy removes what an interrupted or earlier update left beside target.
// A file that another update may still be writing is kept.
func Tidy(target string) {
	dir := filepath.Dir(target)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	for _, entry := range entries {
		name := entry.Name()
		if replaced(filepath.Base(target), name) {
			os.Remove(filepath.Join(dir, name))
		} else if strings.HasPrefix(name, stagePrefix) {
			if fi, err := entry.Info(); err == nil && fi.Mode().IsRegular() && time.Since(fi.ModTime()) > time.Hour {
				os.Remove(filepath.Join(dir, name))
			}
		}
	}
}

func probe(ctx context.Context, path string) (string, error) {
	// A scanner may hold a new executable for a while before its first start.
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	out, err := exec.CommandContext(ctx, path, "--version").Output()
	return strings.TrimSpace(string(out)), err
}

func fileError(err error, dir string) error {
	if errors.Is(err, fs.ErrPermission) || readOnly(err) {
		return &Error{Denied, fmt.Sprintf("no tienes permiso para escribir en %s%s", dir, elevate())}
	}
	return &Error{Failed, fmt.Sprintf("no se pudo sustituir el ejecutable en %s, la versión instalada no ha cambiado", dir)}
}

func checksum(list []byte, name string) (sum [sha256.Size]byte, ok bool) {
	for line := range strings.Lines(string(list)) {
		fields := strings.Fields(line)
		if len(fields) == 2 && strings.TrimPrefix(fields[1], "*") == name && len(fields[0]) == hex.EncodedLen(len(sum)) {
			_, err := hex.Decode(sum[:], []byte(fields[0]))
			return sum, err == nil
		}
	}
	return sum, false
}

func (u *Updater) do(ctx context.Context, method, url string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, url, nil)
	if err != nil {
		return nil, errUnavailable
	}
	req.Header.Set("User-Agent", "WhatsCLI")
	client := *u.Client
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 5 || via[0].URL.Scheme == "https" && next.URL.Scheme != "https" {
			return errors.New("redirect refused")
		}
		return nil
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, transportError(ctx, err)
	}
	return resp, nil
}

func (u *Updater) get(ctx context.Context, url string, limit int64, progress func(done, total int64)) ([]byte, error) {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	stall := time.AfterFunc(u.Stall, func() { cancel(errStalled) })
	defer stall.Stop()
	resp, err := u.do(ctx, http.MethodGet, url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	total := resp.ContentLength
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return nil, errAbsent
	case resp.StatusCode != http.StatusOK || total > limit:
		return nil, errUnavailable
	}
	data := make([]byte, 0, max(total, 0))
	chunk := make([]byte, 64<<10)
	for {
		n, err := resp.Body.Read(chunk)
		if n > 0 {
			stall.Reset(u.Stall)
			if int64(len(data)+n) > limit {
				return nil, errUnavailable
			}
			data = append(data, chunk[:n]...)
			if progress != nil {
				progress(int64(len(data)), total)
			}
		}
		if err == io.EOF {
			return data, nil
		}
		if err != nil {
			return nil, transportError(ctx, err)
		}
	}
}

func transportError(ctx context.Context, err error) error {
	if context.Cause(ctx) == errStalled {
		return errStalled
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	var cert *tls.CertificateVerificationError
	if errors.As(err, &cert) {
		return errCertificate
	}
	return errNetwork
}

// sink remembers a failed write, to tell a full disk from a damaged archive.
type sink struct {
	w   io.Writer
	err error
}

func (s *sink) Write(p []byte) (int, error) {
	n, err := s.w.Write(p)
	if err != nil {
		s.err = err
	}
	return n, err
}
