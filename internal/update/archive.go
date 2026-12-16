package update

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"io"
	"strings"
)

// extract copies the executable out of a release archive. Only a regular
// file at the root of the archive is copied to disk.
func extract(archive []byte, windows bool, dst io.Writer) error {
	var src io.Reader
	if windows {
		files, err := zip.NewReader(bytes.NewReader(archive), int64(len(archive)))
		if err != nil {
			return errArchive
		}
		for _, f := range files.File {
			if entry(f.Name) == "whatscli.exe" && f.Mode().IsRegular() {
				if f.UncompressedSize64 > maxBinary {
					return errArchive
				}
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
		defer unpacked.Close()
		// Bound decompression even when other entries precede the binary.
		files := tar.NewReader(io.LimitReader(unpacked, maxBinary+maxArchive))
		for src == nil {
			header, err := files.Next()
			if err != nil {
				return errArchive
			}
			if entry(header.Name) == "whatscli" && header.Typeflag == tar.TypeReg {
				if header.Size > maxBinary {
					return errArchive
				}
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
	return strings.TrimPrefix(strings.ReplaceAll(name, `\`, "/"), "./")
}
