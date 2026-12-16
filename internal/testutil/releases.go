package testutil

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// ReleaseRepo is the repository that Releases pretends to host.
const ReleaseRepo = "owner/project"

// ReleaseArchive packs binary the way the release workflow does for goos.
func ReleaseArchive(t testing.TB, version, goos, goarch string, binary []byte) (name string, data []byte) {
	t.Helper()
	var out bytes.Buffer
	notes := []byte("synthetic release\n")
	name = "whatscli_" + version + "_" + goos + "_" + goarch
	if goos == "windows" {
		files := zip.NewWriter(&out)
		for file, body := range map[string][]byte{"README.md": notes, "whatscli.exe": binary} {
			// A test binary is large. Do not spend the run compressing it.
			w, err := files.CreateHeader(&zip.FileHeader{Name: file, Method: zip.Store})
			if err == nil {
				_, err = w.Write(body)
			}
			if err != nil {
				t.Fatal(err)
			}
		}
		if err := files.Close(); err != nil {
			t.Fatal(err)
		}
		return name + ".zip", out.Bytes()
	}
	packed, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	files := tar.NewWriter(packed)
	for _, file := range []struct {
		name string
		body []byte
	}{{"README.md", notes}, {"whatscli", binary}} {
		err := files.WriteHeader(&tar.Header{Name: file.name, Mode: 0755, Size: int64(len(file.body)), Typeflag: tar.TypeReg})
		if err == nil {
			_, err = files.Write(file.body)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	if files.Close() != nil || packed.Close() != nil {
		t.Fatal("could not pack the synthetic release")
	}
	return name + ".tar.gz", out.Bytes()
}

// Checksums lists files in the format of sha256sum.
func Checksums(files map[string][]byte) []byte {
	var list strings.Builder
	for name, data := range files {
		fmt.Fprintf(&list, "%x  %s\n", sha256.Sum256(data), name)
	}
	return []byte(list.String())
}

// Releases serves the pages and downloads that an update reads from GitHub,
// on loopback. The keys of assets are "v1.2.3/file". An empty latest tag
// stands for a repository without releases. Downloads redirect once, like
// the real ones do.
func Releases(t testing.TB, latest string, assets map[string][]byte) *httptest.Server {
	t.Helper()
	base := "/" + ReleaseRepo + "/releases"
	mux := http.NewServeMux()
	mux.HandleFunc(base+"/latest", func(w http.ResponseWriter, r *http.Request) {
		if latest == "" {
			http.NotFound(w, r)
			return
		}
		http.Redirect(w, r, base+"/tag/"+latest, http.StatusFound)
	})
	mux.HandleFunc(base+"/tag/", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc(base+"/download/", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/storage/"+strings.TrimPrefix(r.URL.Path, base+"/download/"), http.StatusFound)
	})
	mux.HandleFunc("/storage/", func(w http.ResponseWriter, r *http.Request) {
		data, ok := assets[strings.TrimPrefix(r.URL.Path, "/storage/")]
		if !ok {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		_, _ = w.Write(data)
	})
	mux.HandleFunc("/repos/"+ReleaseRepo+"/releases/latest", func(w http.ResponseWriter, r *http.Request) {
		if latest == "" {
			http.NotFound(w, r)
			return
		}
		fmt.Fprintf(w, `{"tag_name":%q}`, latest)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server
}
