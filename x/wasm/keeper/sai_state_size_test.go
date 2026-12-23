//go:build wasmbench && pebbledb

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	serverconfig "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	pruning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	e7CommitBatch = 200_000
	e7PerpSHA     = "4cd5588996f2c486d0ac66eee24f31aef200780ce72419b9e5ff8adca9e1a28b"
)

type e7Seed struct {
	Name   string
	Layout string
	Keys   int
	Bytes  int64
	Leaves int
	db     *tmdb.PebbleDB
}

type e7Manifest struct {
	Version             int
	Header              tmproto.Header
	Perp, Vault, Trader sdk.AccAddress
	Hashes              saiSweepHashes
	Artifacts           map[string]string
	Seeds               []e7Seed
}

func e7Sizes(t *testing.T) []int {
	t.Helper()
	sizes := []int{0, 10_000, 100_000, 1_000_000}
	target := 10_000_000
	if requested := os.Getenv("WBB_E7_MAINNET_KEYS"); requested != "" {
		var err error
		target, err = strconv.Atoi(requested)
		require.NoError(t, err, "WBB_E7_MAINNET_KEYS must be an integer")
		require.True(t, target > 0 && target < 20_000_000,
			"WBB_E7_MAINNET_KEYS=%d is outside the supported range 1..19999999", target)
	}
	sizes = append(sizes, target)
	slices.Sort(sizes)
	return slices.Compact(sizes)
}

func TestSaiStateSize(t *testing.T) {
	artifactDir, err := filepath.Abs(saiSweepArtifactDir(t))
	require.NoError(t, err)
	artifacts := loadSweepArtifacts(t, artifactDir)
	require.Equal(t, e7PerpSHA, artifacts["perp"].sha256,
		"E7 requires the index/wasm-wide 48-market benchmark perp.wasm (sha256 %s). See the PR for the build patch", e7PerpSHA)

	out, root := os.Getenv("WBB_E7_OUTPUT"), os.Getenv("WBB_E7_SEEDS")
	preparing := os.Getenv("WBB_E7_PREPARE") == "1"
	smoke := root == "" && out == "" && !preparing && os.Getenv("WBB_E7_MAINNET_KEYS") == ""
	sizes := []int{0, 100}
	if smoke {
		root = t.TempDir()
	} else {
		sizes = e7Sizes(t)
		require.True(t, filepath.IsAbs(root), "WBB_E7_SEEDS must be an absolute directory")
	}
	if preparing {
		require.NoError(t, os.Mkdir(root, 0o755), "prepare into a new seed directory")
	}
	t.Chdir(root)
	workload := saiSweepWorkloads[0]
	require.Equal(t, "w1", workload.name)
	artifactHashes := map[string]string{}
	for name, artifact := range artifacts {
		artifactHashes[name] = artifact.sha256
	}

	var manifest e7Manifest
	if preparing || smoke {
		plain := newSaiSweepSample(t, artifacts, workload, sweepPebble)
		_, hashes := measureSaiSweep(t, plain, workload)
		plain.close()
		// Keep the timed commit on the default 10-block pruning cadence.
		// This fixture has fewer than KeepRecent committed heights.
		version := ((max(16, (slices.Max(sizes)+e7CommitBatch-1)/e7CommitBatch)+1)/10+1)*10 - 1
		manifest = e7Manifest{Version: version, Hashes: hashes, Artifacts: artifactHashes}
		for _, size := range sizes {
			for _, layout := range []string{"clustered", "interleaved"} {
				// Both variants share the unpadded checkpoint.
				if size == 0 && layout == "interleaved" {
					continue
				}
				seed, fixture := prepareE7Seed(t, workload, artifacts, size, version, layout)
				manifest.Seeds = append(manifest.Seeds, seed)
				manifest.Header = fixture.ctx.BlockHeader()
				manifest.Perp, manifest.Vault, manifest.Trader = fixture.perp, fixture.vault, fixture.trader
				t.Logf("layout=%s padding=%d leaves=%d pebble_bytes=%d", layout, size, seed.Leaves, seed.Bytes)
			}
		}
		serialized, err := json.Marshal(manifest)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile("manifest.json", serialized, 0o644))
		if preparing {
			return
		}
	} else {
		input, err := os.ReadFile("manifest.json")
		require.NoError(t, err, "prebuild the padded stores with WBB_E7_PREPARE=1")
		require.NoError(t, json.Unmarshal(input, &manifest))
		require.Equal(t, artifactHashes, manifest.Artifacts, "seed Wasm artifacts")
	}
	fixture := saiSweepFixture{ctx: sdk.Context{}.WithBlockHeader(manifest.Header),
		perp: manifest.Perp, vault: manifest.Vault, trader: manifest.Trader, want: filledStatuses(saiSweepAttempts)}
	want := manifest.Hashes
	t.Logf("events=%x perp=%x vault=%x trader=%x", want.Events, want.Perp, want.Vault, want.Trader)

	type cell struct {
		seed    e7Seed
		layers  int
		timer   bool
		pruning pruning.PruningStrategy
	}
	cells := map[string]cell{}
	var variants []string
	add := func(name string, cell cell) {
		variants = append(variants, name)
		cells[name] = cell
	}
	var requested []int
	for _, seed := range manifest.Seeds {
		var err error
		seed.db, err = tmdb.NewPebbleDBWithOpts(seed.Name, ".", &pebble.Options{DisableAutomaticCompactions: true})
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, seed.db.Close()) })
		requested = append(requested, seed.Keys)
		tag := fmt.Sprintf("%s-keys-%d", seed.Layout, seed.Keys)
		for layers := range 3 {
			add(fmt.Sprintf("%s-cache-%d", tag, layers), cell{seed: seed, layers: layers, pruning: pruning.PruningDefault})
		}
		add(tag+"-cache-0-store-timer", cell{seed: seed, timer: true, pruning: pruning.PruningDefault})
		if seed.Keys == slices.Max(sizes) {
			add(tag+"-cache-0-prune-nothing", cell{seed: seed, pruning: pruning.PruningNothing})
		}
	}
	slices.Sort(requested)
	require.Equal(t, sizes, slices.Compact(requested), "requested tiers must be present in the prebuilt seeds")

	replays := t.TempDir()
	// The unpadded replay gives us the exact post-W1 row keys. The first
	// sample of every seed also verifies the full filtered state.
	_, baseHashes, keys := runE7Sweep(t, replays, cells["clustered-keys-0-cache-0"].seed,
		fixture, manifest.Version, 0, false, pruning.PruningDefault, nil)
	require.Equal(t, want, baseHashes)
	seen := map[string]bool{}
	warmups, n := 0, 1
	if !smoke {
		require.True(t, filepath.IsAbs(out), "WBB_E7_OUTPUT must be absolute")
		warmups, n = 5, 30
	}
	results := wasmbench.RunSamples(variants, warmups, n, func(variant string) e7Measurement {
		cell := cells[variant]
		var projection *e7Keys
		if seen[cell.seed.Name] {
			projection = &keys
		}
		got, hashes, _ := runE7Sweep(t, replays, cell.seed, fixture, manifest.Version,
			cell.layers, cell.timer, cell.pruning, projection)
		require.Equal(t, want, hashes, "%s", variant)
		seen[cell.seed.Name] = true
		return got
	})
	if smoke {
		return
	}
	metadata := baselineMetadata(t, artifacts)
	metadata.Experiment, metadata.Lane, metadata.Workload = "e7", "l7", "w1"
	metadata.Commits["l0"] = os.Getenv("WBB_L0_COMMIT")
	require.NotEmpty(t, metadata.Commits["l0"])
	output, err := os.Create(out)
	require.NoError(t, err)
	defer func() { require.NoError(t, output.Close()) }()
	for _, variant := range variants {
		metadata.Variant = variant
		metadata.Load1, err = strconv.ParseFloat(os.Getenv("WBB_E7_LOAD1"), 64)
		require.NoError(t, err)
		metadata.At = time.Now().UTC()
		if cells[variant].timer {
			writeE7Times(t, output, metadata, "store_callback_ms", results[variant], func(m e7Measurement) time.Duration { return m.store })
			continue
		}
		writeE7Times(t, output, metadata, "wall_ms", results[variant], func(m e7Measurement) time.Duration { return m.wall })
		writeE7Times(t, output, metadata, "commit_ms", results[variant], func(m e7Measurement) time.Duration { return m.commit })
		metadata.Metric, metadata.Unit = "pebble_directory_bytes", "bytes"
		require.NoError(t, wasmbench.WriteRecord(output, metadata, []float64{float64(cells[variant].seed.Bytes)}))
		metadata.Metric, metadata.Unit = "wasm_iavl_leaves", "count"
		require.NoError(t, wasmbench.WriteRecord(output, metadata, []float64{float64(cells[variant].seed.Leaves)}))
	}
}

func prepareE7Seed(t *testing.T, workload saiSweepWorkload, artifacts map[string]sweepArtifact, size, version int, layout string) (e7Seed, saiSweepFixture) {
	t.Helper()
	dir := t.TempDir()
	db, err := tmdb.NewPebbleDB("sweep", dir)
	require.NoError(t, err)
	chain, closeApp := openE7App(t, db, true, pruning.PruningDefault)
	defer closeApp()

	fixture := setupSaiSweep(t, chain, testapp.NewContext(chain), artifacts, workload)
	cms := chain.CommitMultiStore()
	batches := (size + e7CommitBatch - 1) / e7CommitBatch
	// Even a small mixed seed sees several insertion batches.
	batch := e7CommitBatch
	var order []int
	if layout == "interleaved" {
		batch = min(batch, max(1, (size+15)/16))
		batches = (size + batch - 1) / batch
		order = rand.New(rand.NewPCG(7, 17)).Perm(size)
	}
	if batches >= version {
		// The caller balances root versions across sizes and layouts.
		t.Fatalf("version %d is too small for %d seed commits", version, batches)
	}
	require.NoError(t, cms.SetInitialVersion(int64(version-batches)))
	chain.Commit()
	store := cms.GetKVStore(chain.GetKey(wasmtypes.StoreKey))
	iter := store.Iterator(nil, nil)
	leaves := 0
	for ; iter.Valid(); iter.Next() {
		leaves++
	}
	require.NoError(t, iter.Close())

	var oracle string
	perpStore := prefix.NewStore(store, wasmtypes.GetContractStorePrefix(fixture.perp))
	require.NoError(t, json.Unmarshal(perpStore.Get([]byte("oracle_address")), &oracle))
	mixed := wasmbench.NewInterleavedPadding(store, fixture.perp, fixture.vault,
		sdk.MustAccAddressFromBech32(oracle), e7Window(fixture))
	for start := 0; start < size; start += batch {
		end := min(size, start+batch)
		if layout == "interleaved" {
			for _, i := range order[start:end] {
				mixed.Set(i)
			}
		} else {
			wasmbench.PadWasmState(store, fixture.perp, start, end)
		}
		cms.Commit()
	}
	require.EqualValues(t, version, chain.LastBlockHeight())
	require.NoError(t, db.DB().Flush())
	name := fmt.Sprintf("%s-%d", layout, size)
	seedDir := name + ".db"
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
	return e7Seed{Name: name, Layout: layout, Keys: size, Bytes: bytes, Leaves: leaves + size}, fixture
}

func e7Window(fixture saiSweepFixture) uint64 {
	return uint64(fixture.ctx.BlockTime().Unix() / 7200)
}

func openE7App(t *testing.T, db *tmdb.PebbleDB, genesis bool, strategy pruning.PruningStrategy) (*app.NibiruApp, func()) {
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
		cfg := serverconfig.DefaultConfig()
		chain = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{},
			baseapp.SetIAVLCacheSize(int(cfg.IAVLCacheSize)),
			baseapp.SetIAVLDisableFastNode(cfg.IAVLDisableFastNode),
			baseapp.SetIAVLLazyLoading(cfg.IAVLLazyLoading),
			baseapp.SetInterBlockCache(store.NewCommitKVStoreCacheManager()),
			baseapp.SetPruning(pruning.NewPruningOptions(strategy)),
		)
		require.Equal(t, pruning.NewPruningOptions(strategy), chain.CommitMultiStore().GetPruning())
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

func runE7Sweep(t *testing.T, dir string, seed e7Seed, fixture saiSweepFixture, version, layers int, storeTimer bool, pruningStrategy pruning.PruningStrategy, keys *e7Keys) (e7Measurement, saiSweepHashes, e7Keys) {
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
	chain, closeApp := openE7App(t, db, false, pruningStrategy)
	defer closeApp()

	require.EqualValues(t, version, chain.LastBlockHeight())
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
	hashes, collected := hashE7Sweep(t, chain, fixture, events, seed.Layout, keys)
	return e7Measurement{wall: wall, commit: commit, store: store}, hashes, collected
}

type e7Keys [2][][]byte

// A full check skips only the generated rows. The repeated samples check
// each real post-sweep row by key, so validation never scans 10M rows per run.
func hashE7Sweep(t *testing.T, chain *app.NibiruApp, fixture saiSweepFixture, events any,
	layout string, keys *e7Keys) (saiSweepHashes, e7Keys) {
	t.Helper()
	hash := func(value any) [32]byte {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		return sha256.Sum256(encoded)
	}
	var collected e7Keys
	hashContract := func(i int, addr sdk.AccAddress) [32]byte {
		store := prefix.NewStore(fixture.ctx.KVStore(chain.GetKey(wasmtypes.StoreKey)), wasmtypes.GetContractStorePrefix(addr))
		var rows [][2]string
		if keys != nil {
			for _, key := range keys[i] {
				value := store.Get(key)
				require.NotNil(t, value, "missing W1 row %x", key)
				rows = append(rows, [2]string{fmt.Sprintf("%x", key), fmt.Sprintf("%x", value)})
			}
			return hash(rows)
		}
		window := e7Window(fixture)
		iter := store.Iterator(nil, nil)
		for ; iter.Valid(); iter.Next() {
			key := iter.Key()
			if layout == "clustered" && strings.HasPrefix(string(key), wasmbench.StatePaddingPrefix) ||
				layout == "interleaved" && wasmbench.IsInterleavedPadding(key, window) {
				continue
			}
			collected[i] = append(collected[i], slices.Clone(key))
			rows = append(rows, [2]string{fmt.Sprintf("%x", key), fmt.Sprintf("%x", iter.Value())})
		}
		require.NoError(t, iter.Close())
		return hash(rows)
	}
	return saiSweepHashes{
		Events: hash(events),
		Perp:   hashContract(0, fixture.perp),
		Vault:  hashContract(1, fixture.vault),
		Trader: hash(chain.BankKeeper.GetAllBalances(fixture.ctx, fixture.trader).String()),
	}, collected
}
