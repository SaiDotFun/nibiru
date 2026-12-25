//go:build wasmbench && cgo && linux

package wasmbench

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// CheckLibrary ties this process to the device and inode the runner verified.
func CheckLibrary(t *testing.T) {
	t.Helper()
	path := os.Getenv("WASM_COMPILE_COST_LIBRARY")
	identity := os.Getenv("WASM_COMPILE_COST_LIBRARY_ID")
	require.NotEmpty(t, path)
	require.NotEmpty(t, identity)
	maps, err := os.ReadFile("/proc/self/maps")
	require.NoError(t, err)
	mapped := make(map[string]struct{})
	for _, line := range strings.Split(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 6 {
			continue
		}
		name := strings.Join(fields[5:], " ")
		if filepath.Base(strings.TrimSuffix(name, " (deleted)")) != filepath.Base(path) {
			continue
		}
		var major, minor uint32
		_, err := fmt.Sscanf(fields[3], "%x:%x", &major, &minor)
		require.NoError(t, err)
		mapped[fmt.Sprintf("%d:%s %s", unix.Mkdev(major, minor), fields[4], name)] = struct{}{}
	}
	expected := identity + " " + path
	require.Contains(t, mapped, expected, "loaded libwasmvm does not match the verified device and inode")
	require.Len(t, mapped, 1, "expected one libwasmvm mapping")
	fmt.Println("LIBWASMVM_MAPPING " + expected)
}

// Load1 reads the host's one-minute load outside a timed operation.
func Load1(t *testing.T) float64 {
	t.Helper()
	raw, err := os.ReadFile("/proc/loadavg")
	require.NoError(t, err)
	fields := strings.Fields(string(raw))
	require.NotEmpty(t, fields)
	load, err := strconv.ParseFloat(fields[0], 64)
	require.NoError(t, err)
	return load
}
