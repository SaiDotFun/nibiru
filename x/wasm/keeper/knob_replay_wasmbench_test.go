//go:build wasmbench && knob_replay

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func init() {
	newKnobReplay = func(t *testing.T, chain func() *app.NibiruApp) (
		func(wasmtypes.WasmEngine) wasmtypes.WasmEngine, func(int, [32]byte, func()),
	) {
		dir := os.Getenv("WBB_KNOB_REPLAY_DIR")
		require.NotEmpty(t, dir, "set WBB_KNOB_REPLAY_DIR")
		require.NoError(t, os.MkdirAll(dir, 0o755))
		manifest, err := os.Create(filepath.Join(dir, "manifest.jsonl"))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, manifest.Close()) })
		encoder := json.NewEncoder(manifest)
		trace := &wasmbench.Trace{
			Snapshot: func(querier wasmvm.Querier, address string) (wvm.Iterator, int) {
				return replaySnapshot(chain(), querier, address)
			},
		}
		var empty wasmbench.Trace
		wrap := func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			wrapped := trace.Wrap(engine)
			empty = *trace
			return wrapped
		}
		record := func(i int, rowDigest [32]byte, call func()) {
			*trace = empty
			trace.Active = true
			call()
			trace.Active = false
			name := fmt.Sprintf("%03d.jsonl", i)
			f, err := os.Create(filepath.Join(dir, name))
			require.NoError(t, err)
			defer func() { require.NoError(t, f.Close()) }()
			digest := sha256.New()
			require.NoError(t, trace.Write(io.MultiWriter(f, digest), filepath.Join(dir, "wasm")))
			require.NoError(t, encoder.Encode(map[string]string{
				"go_record_sha256": fmt.Sprintf("%x", rowDigest),
				"trace_sha256":     fmt.Sprintf("%x", digest.Sum(nil)),
				"trace":            name,
			}))
		}
		return wrap, record
	}
}
