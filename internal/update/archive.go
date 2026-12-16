package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"path"
	"strings"
)

// extract copies the executable out of a release archive. Only a regular
// file at the root of the archive is accepted, and nothing else is read.
func extract(archive []byte, windows bool, dst io.Writer) error {
	var src io.Reader
	if windows {
		files, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return errArchive
		}
		for _, f := range files.File {
			if entry(f.Name) == "whatscli.exe" && f.Mode().IsRegular() {
				body, err := f.Open()
				if err != nil {
					return errArchive
				}
				defer body.Close()
				src = body
				break
			}
		}
	} else {
		unpacked, err := gzip.NewReader(bytes.NewReader(archive))
		if err != nil {
			return errArchive
		}
		files := tar.NewReader(unpacked)
		for src == nil {
			header, err := files.Next()
			if err != nil {
				return errArchive
			}
			if entry(header.Name) == "whatscli" && header.Typeflag == tar.TypeReg {
				src = files
			}
		}
	}
	if src == nil {
		return errArchive
	}
	n, err := io.Copy(dst, io.LimitReader(src, maxBinary+1))
	if err != nil || n == 0 || n > maxBinary {
		return errArchive
	}
	return nil
}

func entry(name string) string {
	return path.Clean(strings.ReplaceAll(name, `\`, "/"))
}
