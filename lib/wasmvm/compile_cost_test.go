//go:build wasmbench && cgo && linux

package wasmvm

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wasmbench"
)

func TestWasmCompileCost(t *testing.T) {
	input := os.Getenv("WASM_COMPILE_COST_INPUT")
	if input == "" {
		t.Skip("set WASM_COMPILE_COST_INPUT to a Wasm file")
	}
	wasmbench.CheckLibrary(t)

	code, err := os.ReadFile(input)
	require.NoError(t, err)
	cache := t.TempDir()
	// Match the capabilities and memory limit configured in app/keepers.go.
	vm, err := NewVM(cache, "iterator,staking,stargate,cosmwasm_1_1,cosmwasm_1_2,cosmwasm_1_3,cosmwasm_1_4", 32, false, 0)
	require.NoError(t, err)
	t.Cleanup(vm.Cleanup)

	var before, after syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &before))
	loadBefore := wasmbench.Load1(t)
	start := time.Now()
	checksum, compileErr := vm.StoreCode(code)
	elapsed := time.Since(start)
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &after))
	loadAfter := wasmbench.Load1(t)

	digest := sha256.Sum256(code)
	row := map[string]any{
		"wall_ns": elapsed.Nanoseconds(), "peak_rss_kib": after.Maxrss,
		"load_1m_before": loadBefore, "load_1m_after": loadAfter,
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
