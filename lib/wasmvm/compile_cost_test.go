//go:build wasmbench && cgo && linux

package wasmvm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestWasmCompileCost(t *testing.T) {
	input := os.Getenv("WASM_COMPILE_COST_INPUT")
	if input == "" {
		t.Skip("set WASM_COMPILE_COST_INPUT to a Wasm file")
	}
	checkCompileCostLibrary(t)

	code, err := os.ReadFile(input)
	require.NoError(t, err)
	cache := t.TempDir()
	// Match the capabilities and memory limit configured in app/keepers.go.
	vm, err := NewVM(cache, "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4", 32, false, 0)
	require.NoError(t, err)
	t.Cleanup(vm.Cleanup)

	var before, after syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &before))
	start := time.Now()
	checksum, compileErr := vm.StoreCode(code)
	elapsed := time.Since(start)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &after))

	digest := sha256.Sum256(code)
	row := map[string]any{
		"wall_ns": elapsed.Nanoseconds(), "peak_rss_kib": after.Maxrss,
		"pre_compile_peak_rss_kib": before.Maxrss,
		"wasm_bytes":               len(code), "wasm_sha256": hex.EncodeToString(digest[:]),
	}
	if compileErr != nil {
		row["error"] = compileErr.Error()
	} else {
		require.EqualValues(t, digest[:], []byte(checksum))
		modules, err := filepath.Glob(filepath.Join(cache, "cache", "modules", "*", "*", fmt.Sprintf("%x.module", checksum)))
		require.NoError(t, err)
		require.Len(t, modules, 1)
		info, err := os.Stat(modules[0])
		require.NoError(t, err)
		require.Positive(t, info.Size())
		row["compiled_module_bytes"] = info.Size()
	}
	output, err := json.Marshal(row)
	require.NoError(t, err)
	fmt.Printf("COMPILE_COST %s\n", output)
}

func checkCompileCostLibrary(t *testing.T) {
	t.Helper()
	path, err := filepath.EvalSymlinks(os.Getenv("WASM_COMPILE_COST_LIBRARY"))
	require.NoError(t, err)
	info, err := os.Stat(path)
	require.NoError(t, err)
	maps, err := os.ReadFile("/proc/self/maps")
	require.NoError(t, err)
	inode := strconv.FormatUint(info.Sys().(*syscall.Stat_t).Ino, 10)
	for _, line := range strings.Split(string(maps), "\n") {
		fields := strings.Fields(line)
		if len(fields) >= 6 && fields[4] == inode && strings.Join(fields[5:], " ") == path {
			return
		}
	}
	t.Fatalf("expected libwasmvm mapping missing for %s", path)
}
