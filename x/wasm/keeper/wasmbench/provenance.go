//go:build wasmbench

package wasmbench

import (
	"bufio"
	"crypto/sha256"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
)

// LoadedLibWasmVMHash hashes the shared library mapped by the running test.
func LoadedLibWasmVMHash() (string, error) {
	maps, err := os.Open("/proc/self/maps")
	if err != nil {
		return "", err
	}
	defer maps.Close()

	// Preserve spaces in the mapped path. Linux appends " (deleted)" when the
	// file was removed or replaced after it was mapped.
	mapping := regexp.MustCompile(`^\S+\s+\S+\s+\S+\s+\S+\s+(\d+)\s+(/.*)$`)
	var path string
	var inode uint64
	scan := bufio.NewScanner(maps)
	for scan.Scan() {
		fields := mapping.FindStringSubmatch(scan.Text())
		if fields == nil {
			continue
		}
		name := filepath.Base(strings.TrimSuffix(fields[2], " (deleted)"))
		if !strings.HasPrefix(name, "libwasmvm.") || !strings.HasSuffix(name, ".so") {
			continue
		}
		if strings.HasSuffix(fields[2], " (deleted)") {
			return "", fmt.Errorf("mapped libwasmvm was deleted: %s", fields[2])
		}
		entryInode, err := strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return "", err
		}
		if path != "" && (path != fields[2] || inode != entryInode) {
			return "", fmt.Errorf("multiple libwasmvm mappings: %s and %s", path, fields[2])
		}
		path, inode = fields[2], entryInode
	}
	if err := scan.Err(); err != nil {
		return "", err
	}
	if path == "" {
		return "", fmt.Errorf("libwasmvm shared library not found in /proc/self/maps")
	}

	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	if info.Sys().(*syscall.Stat_t).Ino != inode {
		return "", fmt.Errorf("mapped libwasmvm was replaced: %s", path)
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, file); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", digest.Sum(nil)), nil
}
