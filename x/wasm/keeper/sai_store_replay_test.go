//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	vm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var replayKinds = [vm.ReplayKinds]string{"get", "set", "delete", "scan", "next"}

func TestSaiStoreReplay(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	workload := saiSweepWorkloads[0]
	require.Equal(t, "w1", workload.name)
	plain := newSaiSweepSample(t, artifacts, workload, sweepPebble)
	_, want := measureSaiSweep(t, plain, workload)
	plain.close()

	trace := &wasmbench.StoreTrace{Context: replayQuerierContext}
	old := app.WasmEngineDecorator
	defer func() { app.WasmEngineDecorator = old }()
	app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		return wasmbench.WrapEngine(engine, trace)
	}
	recorded := newSaiSweepSample(t, artifacts, workload, sweepPebble)
	defer recorded.close()
	ctx := recorded.fixture.ctx
	trace.Key = recorded.chain.GetKey(wasmtypes.StoreKey)
	recordRoot, ok := ctx.MultiStore().GetKVStore(trace.Key).(*cachekv.Store)
	require.True(t, ok, "the committed app must use the delivery cache over IAVL")
	preSweep := recordRoot.Copy()

	trace.Start(ctx)
	events := recorded.chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: ctx.BlockHeight()}).Events
	trace.Prepare()
	require.Equal(t, recorded.fixture.want, outcomeStatuses(events))
	got := hashSaiSweep(t, recorded, events)
	require.Equal(t, want, got)
	t.Logf("events=%x perp=%x vault=%x trader=%x", got.Events, got.Perp, got.Vault, got.Trader)
	t.Logf("operation counts %v: %v", replayKinds, trace.Counts)
	require.Positive(t, trace.Counts[vm.ReplayGet])
	require.Positive(t, trace.Counts[vm.ReplaySet])
	require.Positive(t, trace.Counts[vm.ReplayNext])

	gasRegister := wasmtypes.NewDefaultWasmGasRegister()
	gas := func() (sdk.GasMeter, vm.GasMeter) {
		meter := sdk.NewInfiniteGasMeter()
		return meter, keeper.NewMultipliedGasMeter(meter, gasRegister)
	}
	variants := []string{"direct", "cgo-driver", "cgo-driver-load"}
	// Lock the caller so the background variant must enter C from a second OS thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	replay := func(variant string, verify, perOp bool) wasmbench.ReplayTiming {
		root := preSweep.Copy()
		run := func() (wasmbench.ReplayTiming, error) {
			return trace.Replay(root, gas, variant != "direct", verify, perOp)
		}
		var timing wasmbench.ReplayTiming
		var err error
		if variant == "cgo-driver-load" {
			timing, err = replayUnderLoad(run)
		} else {
			timing, err = run()
		}
		require.NoError(t, err, variant)
		if verify {
			for _, addr := range []sdk.AccAddress{recorded.fixture.perp, recorded.fixture.vault} {
				require.Equal(t, replayContractState(recordRoot, addr), replayContractState(root, addr), variant)
			}
		}
		return timing
	}
	for _, variant := range variants {
		replay(variant, true, false)
	}

	fixedCall := newReplayFixedCall(t, ctx, recorded.fixture.perp, gasRegister)
	path := os.Getenv("WBB_E2_OUTPUT")
	if path == "" {
		fixedCall.measure("cold-module")
		fixedCall.measure("warm-module")
		fixedCall.measure("warm-module")
		return
	}
	traceFile, err := os.Create(path + ".trace.jsonl")
	require.NoError(t, err)
	require.NoError(t, trace.WriteTrace(traceFile))
	require.NoError(t, traceFile.Close())
	record := baselineMetadata(t, artifacts)
	record.Experiment, record.Lane, record.Workload = "e2", "l2", workload.name
	record.Commits["l0"] = os.Getenv("WBB_L0_COMMIT")
	require.NotEmpty(t, record.Commits["l0"])
	file, err := os.Create(path)
	require.NoError(t, err)
	defer func() { require.NoError(t, file.Close()) }()
	const warmups, count = 5, 30
	totals := wasmbench.RunSamples(variants, warmups, count, func(variant string) float64 {
		return float64(replay(variant, false, false).Wall) / float64(time.Millisecond)
	})
	for _, variant := range variants {
		record.Variant = variant
		writeReplayMetric(t, file, record, "wall_ms", "ms", totals[variant])
	}
	delta := make([]float64, count)
	for i := range delta {
		delta[i] = totals["cgo-driver"][i] - totals["direct"][i]
	}
	record.Variant = "cgo-minus-direct"
	writeReplayMetric(t, file, record, "wall_ms", "ms", delta)
	t.Logf("first pair: B4 %.3f ms, B3 %.3f ms", totals["direct"][0], delta[0])

	// The per-op clocks are deliberately absent from the total samples.
	perOp := wasmbench.RunSamples(variants, warmups, count, func(variant string) wasmbench.ReplayTiming {
		return replay(variant, false, true)
	})
	for _, variant := range variants {
		record.Variant = variant
		for kind, name := range replayKinds {
			if trace.Counts[kind] == 0 {
				continue
			}
			values := make([]float64, count)
			for i, timing := range perOp[variant] {
				values[i] = float64(timing.Ops[kind]) / float64(trace.Counts[kind])
			}
			writeReplayMetric(t, file, record, "db_"+name+"_ns_per_op", "ns/op", values)
		}
	}
	record.Variant = "trace"
	for kind, name := range replayKinds {
		writeReplayMetric(t, file, record, "db_"+name+"_calls", "count", []float64{float64(trace.Counts[kind])})
	}

	record.Artifacts["cyberpunk.wasm"] = fixedCall.hash
	fixed := wasmbench.RunSamples([]string{"cold-module", "warm-module"}, warmups, count, fixedCall.measure)
	for _, variant := range []string{"cold-module", "warm-module"} {
		record.Variant = variant
		writeReplayMetric(t, file, record, "fixed_call_ms", "ms", fixed[variant])
	}
}

func replayQuerierContext(q vm.Querier) sdk.Context {
	switch handler := q.(type) {
	case keeper.QueryHandler:
		return handler.Ctx
	case *keeper.QueryHandler:
		return handler.Ctx
	default:
		panic(fmt.Sprintf("unsupported replay querier %T", q))
	}
}

func replayContractState(root sdk.KVStore, addr sdk.AccAddress) [][2]string {
	store := prefix.NewStore(root, wasmtypes.GetContractStorePrefix(addr))
	it := store.Iterator(nil, nil)
	defer it.Close()
	var pairs [][2]string
	for ; it.Valid(); it.Next() {
		pairs = append(pairs, [2]string{string(it.Key()), string(it.Value())})
	}
	return pairs
}

func replayUnderLoad(run func() (wasmbench.ReplayTiming, error)) (wasmbench.ReplayTiming, error) {
	stop, ready, drained := make(chan struct{}), make(chan struct{}), make(chan struct{})
	go func() {
		defer close(drained)
		retained := make([][]byte, 128)
		for i := 0; ; i++ {
			retained[i%len(retained)] = make([]byte, 4096)
			if i == len(retained) {
				close(ready)
			}
			select {
			case <-stop:
				runtime.KeepAlive(retained)
				return
			default:
			}
		}
	}()
	<-ready
	type result struct {
		timing wasmbench.ReplayTiming
		err    error
	}
	out := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		timing, err := run()
		out <- result{timing, err}
	}()
	got := <-out
	close(stop)
	<-drained
	return got.timing, got.err
}

func writeReplayMetric(t *testing.T, file *os.File, record wasmbench.Record, metric, unit string, values []float64) {
	t.Helper()
	load, err := os.ReadFile("/proc/loadavg")
	require.NoError(t, err)
	record.Load1, err = strconv.ParseFloat(strings.Fields(string(load))[0], 64)
	require.NoError(t, err)
	record.At, record.Metric, record.Unit = time.Now().UTC(), metric, unit
	require.NoError(t, wasmbench.WriteRecord(file, record, values))
}

type replayFixedCall struct {
	hash    string
	measure func(string) float64
}

func newReplayFixedCall(t *testing.T, ctx sdk.Context, addr sdk.AccAddress, gasRegister wasmtypes.GasRegister) replayFixedCall {
	t.Helper()
	// Cyberpunk's instantiate returns an empty Response without using deps.
	code, err := os.ReadFile("../../../lib/cosmwasm-vm/testdata/cyberpunk.wasm")
	require.NoError(t, err)
	type module struct {
		vm       *vm.VM
		checksum vm.Checksum
	}
	modules := make(map[string]module)
	for variant, size := range map[string]uint32{"cold-module": 0, "warm-module": 32} {
		engine, err := vm.NewVM(t.TempDir(), "", 32, false, size)
		require.NoError(t, err)
		t.Cleanup(engine.Cleanup)
		checksum, err := engine.StoreCode(code)
		require.NoError(t, err)
		modules[variant] = module{vm: engine, checksum: checksum}
	}
	env, info := wasmtypes.NewEnv(ctx, addr), wasmtypes.NewInfo(addr, nil)
	deser := wvm.UFraction{Numerator: keeper.DefaultDeserializationCostPerByte * wasmtypes.DefaultGasMultiplier, Denominator: 1}
	return replayFixedCall{
		hash: fmt.Sprintf("%x", sha256.Sum256(code)),
		measure: func(variant string) float64 {
			m := modules[variant]
			before, err := m.vm.GetMetrics()
			require.NoError(t, err)
			meter := sdk.NewGasMeter(10_000_000)
			cp := keeper.NewMultipliedGasMeter(meter, gasRegister)
			start := time.Now()
			response, used, err := m.vm.Instantiate(m.checksum, env, info, []byte("{}"), nil, vm.GoAPI{}, nil, cp,
				gasRegister.ToWasmVMGas(meter.Limit()-meter.GasConsumedToLimit()), deser)
			meter.ConsumeGas(gasRegister.FromWasmVMGas(used), "Wasm execution")
			elapsed := time.Since(start)
			require.NoError(t, err)
			require.Empty(t, response.Messages)
			require.Empty(t, response.Events)
			require.Empty(t, response.Attributes)
			require.Empty(t, response.Data)
			after, err := m.vm.GetMetrics()
			require.NoError(t, err)
			if variant == "cold-module" {
				require.Equal(t, before.HitsFsCache+1, after.HitsFsCache)
			} else if before.HitsFsCache > 0 {
				require.Equal(t, before.HitsMemoryCache+1, after.HitsMemoryCache)
			}
			return float64(elapsed) / float64(time.Millisecond)
		},
	}
}
