package plan

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"crypto/sha512"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func tarGz(t *testing.T, files map[string]string) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	tw := tar.NewWriter(zw)
	for name, body := range files {
		require.NoError(t, tw.WriteHeader(&tar.Header{
			Name: name, Mode: 0o755, Size: int64(len(body)), Typeflag: tar.TypeReg,
		}))
		_, err := tw.Write([]byte(body))
		require.NoError(t, err)
	}
	require.NoError(t, tw.Close())
	require.NoError(t, zw.Close())
	return buf.Bytes()
}

func TestDownloadUpgradeTarGzOverHTTP(t *testing.T) {
	archive := tarGz(t, map[string]string{
		"nibiru_v3/bin/nibid": "binary", "nibiru_v3/README": "docs",
	})
	srv := httptest.NewServer(http.HandlerFunc(
		func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Query().Has("checksum") {
				http.Error(w, "checksum sent upstream", http.StatusBadRequest)
				return
			}
			_, _ = w.Write(archive)
		}))
	defer srv.Close()

	// The binary sits in a subdirectory, so neither bin/nibid nor nibid exists.
	sum := sha256.Sum256(archive)
	url := fmt.Sprintf("%s/nibid.tar.gz?checksum=sha256:%x", srv.URL, sum)
	err := DownloadUpgrade(t.TempDir(), url, "nibid")
	require.ErrorContains(t, err, "does not contain a bin/nibid or nibid file")

	archive = tarGz(t, map[string]string{"bin/nibid": "binary", "README": "docs"})
	sum512 := sha512.Sum512(archive)
	dst := t.TempDir()
	url = fmt.Sprintf("%s/nibid.tgz?checksum=%x", srv.URL, sum512)
	require.NoError(t, DownloadUpgrade(dst, url, "nibid"))
	requireFileEquals(t, filepath.Join(dst, "bin", "nibid"),
		&TestFile{Contents: []byte("binary")})
	requireFileExistsAndIsExecutable(t, filepath.Join(dst, "bin", "nibid"))
}

func TestDownloadUpgradeRejectsEscapingEntry(t *testing.T) {
	src := filepath.Join(t.TempDir(), "evil.tar.gz")
	archive := tarGz(t, map[string]string{"../outside": "x", "bin/nibid": "y"})
	require.NoError(t, os.WriteFile(src, archive, 0o644))
	dst := filepath.Join(t.TempDir(), "dst")
	url := fmt.Sprintf("file://%s?checksum=sha256:%x", src, sha256.Sum256(archive))
	require.ErrorContains(t, DownloadUpgrade(dst, url, "nibid"), "escapes")
	_, err := os.Stat(filepath.Join(filepath.Dir(dst), "outside"))
	require.True(t, os.IsNotExist(err))
}

func TestDownloadUpgradeSingleFileTarGz(t *testing.T) {
	src := filepath.Join(t.TempDir(), "one.tar.gz")
	archive := tarGz(t, map[string]string{"nibid-linux-amd64": "binary"})
	require.NoError(t, os.WriteFile(src, archive, 0o644))
	dst := t.TempDir()
	url := fmt.Sprintf("file://%s?checksum=sha256:%x", src, sha256.Sum256(archive))
	require.NoError(t, DownloadUpgrade(dst, url, "nibid"))
	requireFileEquals(t, filepath.Join(dst, "bin", "nibid"),
		&TestFile{Contents: []byte("binary")})
}

func TestParseChecksum(t *testing.T) {
	for _, tc := range []struct {
		value, err string
	}{
		{value: "md5:" + string(bytes.Repeat([]byte("a"), 32))},
		{value: string(bytes.Repeat([]byte("b"), 40))},
		{value: "crc32:00", err: "unsupported checksum type"},
		{value: "sha256:zz", err: "invalid checksum"},
	} {
		_, _, err := parseChecksum(tc.value)
		if tc.err == "" {
			require.NoError(t, err, tc.value)
		} else {
			require.ErrorContains(t, err, tc.err, tc.value)
		}
	}
}
