package plan

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"crypto/md5"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/sha512"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	neturl "net/url"
	"os"
	"path/filepath"
	"strings"
)

// fetchWithChecksum reads a file:// or http(s):// URL and checks its body
// against the URL's checksum query parameter, written as "type:hex" with
// type md5, sha1, sha256 or sha512, or as bare hex whose length names the
// type.
func fetchWithChecksum(rawURL string) ([]byte, error) {
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return nil, err
	}
	newHash, want, err := parseChecksum(u.Query().Get("checksum"))
	if err != nil {
		return nil, err
	}

	var data []byte
	switch u.Scheme {
	case "file", "":
		data, err = os.ReadFile(u.Path)
	case "http", "https":
		data, err = httpGet(u)
	default:
		return nil, fmt.Errorf("unsupported url scheme %q", u.Scheme)
	}
	if err != nil {
		return nil, err
	}

	h := newHash()
	h.Write(data)
	if got := hex.EncodeToString(h.Sum(nil)); got != want {
		return nil, fmt.Errorf(
			"Checksums did not match for %s.\nExpected: %s\nGot: %s",
			filepath.Base(u.Path), want, got,
		)
	}
	return data, nil
}

func httpGet(u *neturl.URL) ([]byte, error) {
	u2 := *u
	q := u2.Query()
	q.Del("checksum")
	u2.RawQuery = q.Encode()
	resp, err := http.Get(u2.String())
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("bad response code: %d", resp.StatusCode)
	}
	return io.ReadAll(resp.Body)
}

func parseChecksum(value string) (func() hash.Hash, string, error) {
	kind, sum, found := strings.Cut(value, ":")
	if !found {
		sum = kind
		switch len(sum) {
		case 32:
			kind = "md5"
		case 40:
			kind = "sha1"
		case 64:
			kind = "sha256"
		case 128:
			kind = "sha512"
		}
	}
	sum = strings.ToLower(sum)
	if _, err := hex.DecodeString(sum); err != nil {
		return nil, "", fmt.Errorf("invalid checksum %q: %w", value, err)
	}
	switch kind {
	case "md5":
		return md5.New, sum, nil
	case "sha1":
		return sha1.New, sum, nil
	case "sha256":
		return sha256.New, sum, nil
	case "sha512":
		return sha512.New, sum, nil
	}
	return nil, "", fmt.Errorf("unsupported checksum type in %q", value)
}

// archiveKind names the archive format from the URL path extension, or
// returns "" for a single file.
func archiveKind(rawURL string) string {
	u, err := neturl.Parse(rawURL)
	if err != nil {
		return ""
	}
	p := strings.ToLower(u.Path)
	switch {
	case strings.HasSuffix(p, ".zip"):
		return "zip"
	case strings.HasSuffix(p, ".tar.gz"), strings.HasSuffix(p, ".tgz"):
		return "tar.gz"
	case strings.HasSuffix(p, ".tar"):
		return "tar"
	}
	return ""
}

type archiveEntry struct {
	name string
	mode os.FileMode
	body []byte
}

// readArchive returns the regular files of an archive.
func readArchive(kind string, data []byte) ([]archiveEntry, error) {
	switch kind {
	case "zip":
		return readZip(data)
	case "tar.gz":
		zr, err := gzip.NewReader(bytes.NewReader(data))
		if err != nil {
			return nil, err
		}
		defer zr.Close()
		return readTar(zr)
	case "tar":
		return readTar(bytes.NewReader(data))
	}
	return nil, fmt.Errorf("unsupported archive %q", kind)
}

func readZip(data []byte) ([]archiveEntry, error) {
	zr, err := zip.NewReader(bytes.NewReader(data), int64(len(data)))
	if err != nil {
		return nil, err
	}
	var out []archiveEntry
	for _, f := range zr.File {
		if !f.Mode().IsRegular() {
			continue
		}
		rc, err := f.Open()
		if err != nil {
			return nil, err
		}
		body, err := io.ReadAll(rc)
		rc.Close()
		if err != nil {
			return nil, err
		}
		out = append(out, archiveEntry{f.Name, f.Mode().Perm() | 0o600, body})
	}
	return out, nil
}

func readTar(r io.Reader) ([]archiveEntry, error) {
	tr := tar.NewReader(r)
	var out []archiveEntry
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		if hdr.Typeflag != tar.TypeReg {
			continue
		}
		body, err := io.ReadAll(tr)
		if err != nil {
			return nil, err
		}
		mode := os.FileMode(hdr.Mode).Perm() | 0o600
		out = append(out, archiveEntry{hdr.Name, mode, body})
	}
}

// writeArchive writes every entry under dst.
func writeArchive(dst string, entries []archiveEntry) error {
	for _, e := range entries {
		path, err := archivePath(dst, e.name)
		if err != nil {
			return err
		}
		if err := writeFile(path, e.body, e.mode); err != nil {
			return err
		}
	}
	return nil
}

// archivePath joins name under dst and refuses entries that escape it.
func archivePath(dst, name string) (string, error) {
	path := filepath.Join(dst, name)
	rel, err := filepath.Rel(dst, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(os.PathSeparator)) {
		return "", fmt.Errorf("archive entry %q escapes the target directory", name)
	}
	return path, nil
}

func writeFile(path string, data []byte, mode os.FileMode) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, data, mode)
}
