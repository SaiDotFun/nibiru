//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestWasmCompilerCold(t *testing.T) {
	dir := os.Getenv("SAI_SWEEP_ARTIFACTS")
	if dir == "" {
		t.Skip("set SAI_SWEEP_ARTIFACTS")
	}
	dir, err := filepath.Abs(dir)
	require.NoError(t, err)
	t.Chdir(t.TempDir())

	names := []string{"vault_token_minter", "oracle", "perp", "vault", "sai_pulse"}
	probe := &compilerProbe{t: t, artifacts: make(map[string]string), uploads: make(map[string]time.Duration)}
	for _, name := range names {
		code, err := os.ReadFile(filepath.Join(dir, name+".wasm"))
		require.NoError(t, err)
		probe.artifacts[fmt.Sprintf("%x", sha256.Sum256(code))] = name
	}
	oldDecorator := app.WasmEngineDecorator
	t.Cleanup(func() { app.WasmEngineDecorator = oldDecorator })
	app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		probe.WasmEngine = engine
		return probe
	}

	oldMaxSize := wasmtypes.MaxWasmSize
	t.Cleanup(func() { wasmtypes.MaxWasmSize = oldMaxSize })
	wasmtypes.MaxWasmSize = 3 * 1024 * 1024
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	deploySweepContracts(t, chain, ctx, owner, dir)
	require.Empty(t, probe.artifacts, "all five contracts must reach the cold instantiate path")
}

type compilerProbe struct {
	wasmtypes.WasmEngine
	t         *testing.T
	artifacts map[string]string
	uploads   map[string]time.Duration
}

func (p *compilerProbe) StoreCode(code wasmvm.WasmCode) (wasmvm.Checksum, error) {
	start := time.Now()
	checksum, err := p.WasmEngine.StoreCode(code)
	elapsed := time.Since(start)
	key := fmt.Sprintf("%x", checksum)
	if _, ok := p.artifacts[key]; ok {
		p.uploads[key] = elapsed
	}
	return checksum, err
}

func (p *compilerProbe) Instantiate(
	checksum wasmvm.Checksum, env wvm.Env, info wvm.MessageInfo, initMsg []byte,
	store wasmvm.KVStore, api wasmvm.GoAPI, querier wasmvm.Querier, meter wasmvm.GasMeter,
	limit uint64, deserCost wvm.UFraction,
) (*wvm.Response, uint64, error) {
	key := fmt.Sprintf("%x", checksum)
	name, measured := p.artifacts[key]
	if !measured {
		return p.WasmEngine.Instantiate(checksum, env, info, initMsg, store, api, querier, meter, limit, deserCost)
	}

	// Upload writes a compiled module to disk. Keep the raw Wasm so the first
	// instantiate has to compile it again through the actual cache miss path.
	files, err := filepath.Glob(filepath.Join("data", "wasm", "cache", "modules", "*", "*", key+".module"))
	require.NoError(p.t, err)
	require.Len(p.t, files, 1, "compiled module for %s", name)
	require.NoError(p.t, os.Remove(files[0]))
	before, err := p.WasmEngine.GetMetrics()
	require.NoError(p.t, err)
	start := time.Now()
	response, gas, err := p.WasmEngine.Instantiate(checksum, env, info, initMsg, store, api, querier, meter, limit, deserCost)
	cold := time.Since(start)
	require.NoError(p.t, err)
	after, err := p.WasmEngine.GetMetrics()
	require.NoError(p.t, err)
	require.Greater(p.t, after.Misses, before.Misses, "first call must miss the module cache")
	require.Positive(p.t, p.uploads[key], "contract upload was timed")
	p.t.Logf("E8_COLD contract=%s sha256=%s compile_ns=%d first_call_ns=%d", name, key, p.uploads[key].Nanoseconds(), cold.Nanoseconds())
	delete(p.artifacts, key)
	return response, gas, nil
}
