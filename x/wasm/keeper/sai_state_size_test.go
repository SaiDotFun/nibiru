//go:build wasmbench && pebbledb

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const e7CommitBatch = 200_000

type e7Seed struct {
	db      *tmdb.PebbleDB
	fixture saiSweepFixture
	bytes   int64
	leaves  int
}

func TestSaiStateSize(t *testing.T) {
	artifactDir, err := filepath.Abs(saiSweepArtifactDir(t))
	require.NoError(t, err)
	artifacts := loadSweepArtifacts(t, artifactDir)
	t.Chdir(t.TempDir())
	workload := saiSweepWorkloads[0]
	require.Equal(t, "w1", workload.name)

	sizes, warmups, n := []int{0, 100}, 0, 1
	out := os.Getenv("WBB_E7_OUTPUT")
	var output *os.File
	var metadata wasmbench.Record
	if out != "" {
		warmups, n = 5, 30
		sizes = []int{0, 10_000, 100_000, 1_000_000}
		if mainnet := os.Getenv("WBB_E7_MAINNET_KEYS"); mainnet != "" {
			count, err := strconv.Atoi(mainnet)
			require.NoError(t, err)
			require.Positive(t, count)
			if count < 20_000_000 {
				sizes = append(sizes, count)
			}
		} else {
			sizes = append(sizes, 10_000_000)
		}
		slices.Sort(sizes)
		sizes = slices.Compact(sizes)

		metadata = baselineMetadata(t, artifacts)
		metadata.Experiment, metadata.Lane, metadata.Workload = "e7", "l7", "w1"
		metadata.Commits["l0"] = os.Getenv("WBB_L0_COMMIT")
		require.NotEmpty(t, metadata.Commits["l0"])
		require.True(t, filepath.IsAbs(out))
		output, err = os.Create(out)
		require.NoError(t, err)
		defer func() { require.NoError(t, output.Close()) }()
	}

	plain := newSaiSweepSample(t, artifacts, workload, sweepPebble)
	_, want := measureSaiSweep(t, plain, workload)
	plain.close()
	t.Logf("events=%x perp=%x vault=%x trader=%x", want.Events, want.Perp, want.Vault, want.Trader)

	// Use the same version in each cell so any commit pruning depends on the
	// same block height. W1 itself keeps the base fixture's block header.
	version := 1 + (slices.Max(sizes)+e7CommitBatch-1)/e7CommitBatch
	type cell struct {
		seed       e7Seed
		layers     int
		storeTimer bool
	}
	cells := map[string]cell{}
	var variants []string
	for _, size := range sizes {
		seed := prepareE7Seed(t, workload, artifacts, size, version)
		t.Logf("padding=%d leaves=%d pebble_bytes=%d", size, seed.leaves, seed.bytes)
		for layers := range 3 {
			name := fmt.Sprintf("pebble-keys-%d-cache-%d", size, layers)
			cells[name] = cell{seed: seed, layers: layers}
			variants = append(variants, name)
		}
		name := fmt.Sprintf("pebble-keys-%d-cache-0-store-timer", size)
		cells[name] = cell{seed: seed, storeTimer: true}
		variants = append(variants, name)
	}
	replays := t.TempDir()
	results := wasmbench.RunSamples(variants, warmups, n, func(variant string) e7Measurement {
		cell := cells[variant]
		got, hashes := runE7Sweep(t, replays, cell.seed, cell.layers, cell.storeTimer)
		require.Equal(t, want, hashes, "%s", variant)
		return got
	})
	for _, variant := range variants {
		if output == nil {
			continue
		}
		metadata.Variant = variant
		load, err := os.ReadFile("/proc/loadavg")
		require.NoError(t, err)
		metadata.Load1, err = strconv.ParseFloat(strings.Fields(string(load))[0], 64)
		require.NoError(t, err)
		metadata.At = time.Now().UTC()
		if cells[variant].storeTimer {
			writeE7Times(t, output, metadata, "store_callback_ms", results[variant], func(m e7Measurement) time.Duration { return m.store })
			continue
		}
		writeE7Times(t, output, metadata, "wall_ms", results[variant], func(m e7Measurement) time.Duration { return m.wall })
		writeE7Times(t, output, metadata, "commit_ms", results[variant], func(m e7Measurement) time.Duration { return m.commit })
		metadata.Metric, metadata.Unit = "pebble_directory_bytes", "bytes"
		require.NoError(t, wasmbench.WriteRecord(output, metadata, []float64{float64(cells[variant].seed.bytes)}))
		metadata.Metric, metadata.Unit = "wasm_iavl_leaves", "count"
		require.NoError(t, wasmbench.WriteRecord(output, metadata, []float64{float64(cells[variant].seed.leaves)}))
	}
}

func prepareE7Seed(t *testing.T, workload saiSweepWorkload, artifacts map[string]sweepArtifact, size, version int) e7Seed {
	t.Helper()
	dir := t.TempDir()
	db, err := tmdb.NewPebbleDB("sweep", dir)
	require.NoError(t, err)
	chain, closeApp := openE7App(t, db, true)
	defer closeApp()

	fixture := setupSaiSweep(t, chain, testapp.NewContext(chain), artifacts, workload)
	header := fixture.ctx.BlockHeader()
	cms := chain.CommitMultiStore()
	batches := (size + e7CommitBatch - 1) / e7CommitBatch
	require.NoError(t, cms.SetInitialVersion(int64(version-batches)))
	chain.Commit()
	store := cms.GetKVStore(chain.GetKey(wasmtypes.StoreKey))
	iter := store.Iterator(nil, nil)
	leaves := 0
	for ; iter.Valid(); iter.Next() {
		leaves++
	}
	require.NoError(t, iter.Close())

	for start := 0; start < size; start += e7CommitBatch {
		wasmbench.PadWasmState(store, fixture.perp, start, min(size, start+e7CommitBatch))
		cms.Commit()
	}
	require.EqualValues(t, version, chain.LastBlockHeight())
	require.NoError(t, db.DB().Flush())
	seedDir := filepath.Join(dir, "seed.db")
	require.NoError(t, db.DB().Checkpoint(seedDir))

	var bytes int64
	require.NoError(t, filepath.WalkDir(seedDir, func(_ string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		info, err := entry.Info()
		if err == nil {
			bytes += info.Size()
		}
		return err
	}))
	seedDB, err := tmdb.NewPebbleDB("seed", dir)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, seedDB.Close()) })
	fixture.ctx = sdk.Context{}.WithBlockHeader(header)
	return e7Seed{db: seedDB, fixture: fixture, bytes: bytes, leaves: leaves + size}
}

func openE7App(t *testing.T, db *tmdb.PebbleDB, genesis bool) (*app.NibiruApp, func()) {
	t.Helper()
	var engine wasmtypes.WasmEngine
	previous := app.WasmEngineDecorator
	app.WasmEngineDecorator = func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		engine = vm
		if previous != nil {
			return previous(vm)
		}
		return vm
	}
	defer func() { app.WasmEngineDecorator = previous }()

	var chain *app.NibiruApp
	if genesis {
		chain, _ = testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	} else {
		chain = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{})
	}
	return chain, func() {
		engine.Cleanup()
		require.NoError(t, db.Close())
	}
}

type e7Measurement struct {
	wall, commit, store time.Duration
}

func writeE7Times(t *testing.T, output *os.File, record wasmbench.Record, metric string, values []e7Measurement, value func(e7Measurement) time.Duration) {
	t.Helper()
	samples := make([]float64, len(values))
	for i, measurement := range values {
		samples[i] = float64(value(measurement)) / float64(time.Millisecond)
	}
	record.Metric, record.Unit = metric, "ms"
	require.NoError(t, wasmbench.WriteRecord(output, record, samples))
}

func runE7Sweep(t *testing.T, dir string, seed e7Seed, layers int, storeTimer bool) (e7Measurement, saiSweepHashes) {
	t.Helper()
	sampleDir, err := os.MkdirTemp(dir, "sample-")
	require.NoError(t, err)
	defer func() { require.NoError(t, os.RemoveAll(sampleDir)) }()
	require.NoError(t, seed.db.DB().Checkpoint(filepath.Join(sampleDir, "sweep.db")))
	db, err := tmdb.NewPebbleDB("sweep", sampleDir)
	require.NoError(t, err)
	var storeTime wasmbench.StoreTime
	if storeTimer {
		previous := app.WasmEngineDecorator
		app.WasmEngineDecorator = func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			return wasmbench.WrapEngine(vm, &storeTime)
		}
		defer func() { app.WasmEngineDecorator = previous }()
	}
	chain, closeApp := openE7App(t, db, false)
	defer closeApp()

	fixture := seed.fixture
	header := fixture.ctx.BlockHeader()
	begin := header
	begin.Height = chain.LastBlockHeight() + 1
	chain.BeginBlock(sdk.RequestBeginBlock{Header: begin})
	meter := &sweepGasMeter{GasMeter: sdk.NewInfiniteGasMeter()}
	ctx := chain.NewContext(false, header).WithGasMeter(meter)
	var flushes []func()
	for range layers {
		child, flush := ctx.CacheContext()
		ctx = child
		flushes = append(flushes, flush)
	}

	storeTime = 0
	start := time.Now()
	events := chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: header.Height}).Events
	wall := time.Since(start)
	store := time.Duration(storeTime)

	start = time.Now()
	for i := len(flushes) - 1; i >= 0; i-- {
		flushes[i]()
	}
	chain.Commit()
	commit := time.Since(start)

	require.Equal(t, fixture.want, outcomeStatuses(events))
	require.Len(t, meter.children, 1)
	fixture.ctx = chain.NewUncachedContext(false, header)
	return e7Measurement{wall: wall, commit: commit, store: store}, hashE7Sweep(t, chain, fixture, events)
}

// Hash the same ordered rows as the base test, excluding the reserved
// namespace so the result is comparable to the unpadded sweep.
func hashE7Sweep(t *testing.T, chain *app.NibiruApp, fixture saiSweepFixture, events any) saiSweepHashes {
	t.Helper()
	hash := func(value any) [32]byte {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		return sha256.Sum256(encoded)
	}
	hashContract := func(addr sdk.AccAddress) [32]byte {
		store := prefix.NewStore(fixture.ctx.KVStore(chain.GetKey(wasmtypes.StoreKey)), wasmtypes.GetContractStorePrefix(addr))
		var rows [][2]string
		appendRows := func(start, end []byte) {
			iter := store.Iterator(start, end)
			for ; iter.Valid(); iter.Next() {
				rows = append(rows, [2]string{fmt.Sprintf("%x", iter.Key()), fmt.Sprintf("%x", iter.Value())})
			}
			require.NoError(t, iter.Close())
		}
		padding := []byte(wasmbench.StatePaddingPrefix)
		appendRows(nil, padding)
		appendRows(storetypes.PrefixEndBytes(padding), nil)
		return hash(rows)
	}
	return saiSweepHashes{
		Events: hash(events),
		Perp:   hashContract(fixture.perp),
		Vault:  hashContract(fixture.vault),
		Trader: hash(chain.BankKeeper.GetAllBalances(fixture.ctx, fixture.trader).String()),
	}
}
