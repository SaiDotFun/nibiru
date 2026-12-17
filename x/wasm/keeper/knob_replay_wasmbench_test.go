//go:build wasmbench && knob_replay

package keeper_test

import (
	"fmt"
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
		func(wasmtypes.WasmEngine) wasmtypes.WasmEngine, func(int, func()),
	) {
		dir := os.Getenv("WBB_KNOB_REPLAY_DIR")
		require.NotEmpty(t, dir, "set WBB_KNOB_REPLAY_DIR")
		require.NoError(t, os.MkdirAll(dir, 0o755))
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
		record := func(i int, call func()) {
			*trace = empty
			trace.Active = true
			call()
			trace.Active = false
			f, err := os.Create(filepath.Join(dir, fmt.Sprintf("%03d.jsonl", i)))
			require.NoError(t, err)
			defer func() { require.NoError(t, f.Close()) }()
			require.NoError(t, trace.Write(f, filepath.Join(dir, "wasm")))
		}
		return wrap, record
	}
}
