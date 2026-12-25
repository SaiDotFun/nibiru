//go:build wasmbench

package keeper_test

import (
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
	measureWasmCompilerCold(t, loadSweepArtifacts(t, saiSweepArtifactDir(t)), saiSweepWorkloads[0])
}

func TestWasmCompilerCloseCold(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	for _, workload := range saiSweepWorkloads {
		if workload.close {
			t.Run(workload.name, func(t *testing.T) {
				measureWasmCompilerCold(t, artifacts, workload)
			})
		}
	}
}

func measureWasmCompilerCold(t *testing.T, artifacts map[string]sweepArtifact, workload saiSweepWorkload) {
	t.Helper()
	t.Chdir(t.TempDir())

	probe := &compilerProbe{t: t, workload: workload.name, artifacts: make(map[string]string), uploads: make(map[string]time.Duration)}
	for name, artifact := range artifacts {
		probe.artifacts[artifact.sha256] = name
	}
	oldDecorator := app.WasmEngineDecorator
	t.Cleanup(func() { app.WasmEngineDecorator = oldDecorator })
	app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		probe.WasmEngine = engine
		return probe
	}

	chain, ctx := testapp.NewNibiruTestAppAndContext()
	t.Cleanup(probe.WasmEngine.Cleanup)
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	deploySweepContracts(t, chain, ctx, owner, artifacts, workload.markets, false)
	require.Empty(t, probe.artifacts, "all five contracts must reach the cold instantiate path")
}

func TestWasmCompilerSweep(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	for _, workload := range saiSweepWorkloads {
		t.Run(workload.name, func(t *testing.T) {
			sample := newSaiSweepSample(t, artifacts, workload, sweepPebble)
			defer sample.close()
			measurement, hashes := measureSaiSweep(t, sample, workload)
			t.Logf("E8_SWEEP workload=%s wall_ns=%d cpu_ns=%d commit_ns=%d sdk_gas=%d events=%x perp=%x vault=%x trader=%x",
				workload.name, measurement.wall.Nanoseconds(), measurement.cpu.Nanoseconds(),
				measurement.commit.Nanoseconds(), measurement.gas, hashes.Events, hashes.Perp, hashes.Vault, hashes.Trader)
		})
	}
}

type compilerProbe struct {
	wasmtypes.WasmEngine
	t         *testing.T
	workload  string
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
	p.t.Logf("E8_COLD workload=%s contract=%s sha256=%s compile_ns=%d first_call_ns=%d",
		p.workload, name, key, p.uploads[key].Nanoseconds(), cold.Nanoseconds())
	delete(p.artifacts, key)
	return response, gas, nil
}
