//go:build membaseline && wasmbench && pebbledb && cgo && !nolink_libwasmvm

// This file is compiled as part of x/wasm/keeper through a build overlay, so
// that it can use the Sai sweep fixtures there. See run.py.
package keeper_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/contrib/wasmbench/memory-baseline/memstore"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	mbSends   = 100
	mbChainID = "nibiru-localnet-0"
)

var mbStores = []string{"iavl-pebble", "iavl-memory", "flat-pebble", "memory"}

// mbParts splits a block's time. Its fields add up to the block's wall time:
// Outside is everything that is not a Wasm VM call.
type mbParts struct {
	Contract, JSON, Get, Write, Iterate, Query, API, Outside time.Duration
	// Crossings counts callbacks from the VM into Go.
	Crossings int
}

type mbFrame struct{ callbacks, nested time.Duration }

// mbTimer measures VM calls and every callback they make into Go.
type mbTimer struct {
	mbParts
	top    time.Duration // host time of the outermost calls
	frames []*mbFrame
}

func (m *mbTimer) callback(part *time.Duration, start time.Time) {
	d := time.Since(start)
	*part += d
	m.Crossings++
	m.frames[len(m.frames)-1].callbacks += d
}

func (m *mbTimer) Before(_ wasmbench.Call, cb wasmbench.Callbacks) (wasmbench.Callbacks, func(any, uint64, error)) {
	frame := &mbFrame{}
	m.frames = append(m.frames, frame)
	querier := &mbQuerier{Querier: cb.Querier, m: m, frame: frame}
	human, canonical := cb.API.HumanAddress, cb.API.CanonicalAddress
	cb.Store, cb.Querier = mbKV{cb.Store, m}, querier
	cb.API.HumanAddress = func(b []byte) (string, uint64, error) {
		defer m.callback(&m.API, time.Now())
		return human(b)
	}
	cb.API.CanonicalAddress = func(s string) ([]byte, uint64, error) {
		defer m.callback(&m.API, time.Now())
		return canonical(s)
	}
	start := time.Now()
	return cb, func(any, uint64, error) {
		host := time.Since(start)
		m.Contract += querier.raw - frame.callbacks
		m.JSON += host - querier.raw
		m.frames = m.frames[:len(m.frames)-1]
		if len(m.frames) == 0 {
			m.top += host
		} else {
			m.frames[len(m.frames)-1].nested += host
		}
	}
}

type mbQuerier struct {
	wasmvm.Querier
	m     *mbTimer
	frame *mbFrame
	raw   time.Duration
}

func (*mbQuerier) ObserveRaw([]byte, wvm.GasReport, uint64, error) {}
func (q *mbQuerier) ObserveRawTime(d time.Duration)                { q.raw = d }

func (q *mbQuerier) Query(request wvm.QueryRequest, limit uint64) ([]byte, error) {
	start, nested := time.Now(), q.frame.nested
	response, err := q.Querier.Query(request, limit)
	q.m.callback(&q.m.Query, start)
	q.m.Query -= q.frame.nested - nested // nested VM calls have their own parts
	return response, err
}

type mbKV struct {
	wvm.KVStore
	m *mbTimer
}

func (s mbKV) Get(key []byte) []byte {
	defer s.m.callback(&s.m.Get, time.Now())
	return s.KVStore.Get(key)
}

func (s mbKV) Set(key, value []byte) {
	defer s.m.callback(&s.m.Write, time.Now())
	s.KVStore.Set(key, value)
}

func (s mbKV) Delete(key []byte) {
	defer s.m.callback(&s.m.Write, time.Now())
	s.KVStore.Delete(key)
}

func (s mbKV) Iterator(start, end []byte) wvm.Iterator {
	defer s.m.callback(&s.m.Iterate, time.Now())
	return &mbIterator{s.KVStore.Iterator(start, end), s.m}
}

func (s mbKV) ReverseIterator(start, end []byte) wvm.Iterator {
	defer s.m.callback(&s.m.Iterate, time.Now())
	return &mbIterator{s.KVStore.ReverseIterator(start, end), s.m}
}

// mbIterator times Next, which does the store's work. One VM step calls Valid,
// Key, Value and Next, so timing all four would mostly measure the clock.
type mbIterator struct {
	wvm.Iterator
	m *mbTimer
}

func (it *mbIterator) Next() {
	defer it.m.callback(&it.m.Iterate, time.Now())
	it.Iterator.Next()
}

// mbSeed is one committed state in the forms the stores start from.
type mbSeed struct {
	fixture saiSweepFixture
	height  int64
	iavl    *tmdb.PebbleDB
	flat    *pebble.DB
	rows    map[string][]memstore.Row
	txs     [][]byte
	records int
}

// mbPrepare commits the state just before the measured block. With settled, the
// sweep has already run, so the measured block finds no triggered orders.
func mbPrepare(t *testing.T, workload saiSweepWorkload, artifacts map[string]sweepArtifact, padding int, settled bool) mbSeed {
	t.Helper()
	db, err := tmdb.NewPebbleDB("source", t.TempDir())
	require.NoError(t, err)
	chain, closeApp := mbOpen(t, db, nil, nil, nil)
	fixture := setupSaiSweep(t, chain, testapp.NewContext(chain), artifacts, workload)

	if settled {
		events := chain.EndBlocker(fixture.ctx, sdk.RequestEndBlock{Height: fixture.ctx.BlockHeight()}).Events
		require.Equal(t, fixture.want, outcomeStatuses(events))
		fixture.ctx = fixture.ctx.WithBlockHeight(fixture.ctx.BlockHeight() + 1).
			WithBlockTime(fixture.ctx.BlockTime().Add(time.Second))
	}

	accounts := make([]*secp256k1.PrivKey, mbSends)
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1e12))
	for i := range accounts {
		accounts[i] = secp256k1.GenPrivKeyFromSecret(fmt.Appendf(nil, "memory baseline %d", i))
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, fixture.ctx,
			sdk.AccAddress(accounts[i].PubKey().Address()), coins))
	}
	seed := mbSeed{fixture: fixture, height: fixture.ctx.BlockHeight() - 1, rows: map[string][]memstore.Row{}}
	for i, key := range accounts {
		from := sdk.AccAddress(key.PubKey().Address())
		msg := &banktypes.MsgSend{
			FromAddress: from.String(), ToAddress: sdk.AccAddress(accounts[(i+1)%mbSends].PubKey().Address()).String(),
			Amount: sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1000)),
		}
		number := chain.AccountKeeper.GetAccount(fixture.ctx, from).GetAccountNumber()
		tx, err := sims.GenSignedMockTx(rand.New(rand.NewSource(int64(i))), chain.GetTxConfig(), []sdk.Msg{msg},
			sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1e6)), 500_000, mbChainID, []uint64{number}, []uint64{0}, key)
		require.NoError(t, err)
		bz, err := chain.GetTxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		seed.txs = append(seed.txs, bz)
	}
	if padding > 0 { // part of the same commit, so the height does not change
		wasm := fixture.ctx.KVStore(chain.GetKey(wasmtypes.StoreKey))
		var oracle string
		raw := wasm.Get(append(wasmtypes.GetContractStorePrefix(fixture.perp), "oracle_address"...))
		require.NoError(t, json.Unmarshal(raw, &oracle))
		mixed := wasmbench.NewInterleavedPadding(wasm, fixture.perp, fixture.vault,
			sdk.MustAccAddressFromBech32(oracle), e7Window(fixture))
		for _, i := range rand.New(rand.NewSource(7)).Perm(padding) {
			mixed.Set(i)
		}
	}
	cms := chain.CommitMultiStore()
	require.NoError(t, cms.SetInitialVersion(seed.height))
	chain.Commit()
	require.Equal(t, seed.height, chain.LastBlockHeight())

	seed.flat, err = pebble.Open(t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	for _, key := range chain.GetStoreKeys() {
		if _, ok := key.(*storetypes.KVStoreKey); !ok {
			continue
		}
		name, builder, batch := key.Name(), lthash.NewBuilder(key.Name()), seed.flat.NewBatch()
		it := cms.GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			row := memstore.Row{Key: bytes.Clone(it.Key()), Value: bytes.Clone(it.Value())}
			seed.rows[name] = append(seed.rows[name], row)
			require.NoError(t, builder.Add(row.Key, row.Value))
			require.NoError(t, batch.Set(flat.LiveKey(name, row.Key), row.Value, nil))
			seed.records++
		}
		require.NoError(t, it.Close())
		sum := builder.Summary()
		require.NoError(t, batch.Set(flat.SummaryKey(name), sum[:], nil))
		require.NoError(t, batch.Commit(pebble.Sync))
	}
	_, err = multi.Adopt(seed.flat, seed.height, fixture.ctx.BlockTime())
	require.NoError(t, err)
	require.NoError(t, seed.flat.Flush())
	require.NoError(t, db.DB().Flush())

	dir := t.TempDir()
	require.NoError(t, db.DB().Checkpoint(filepath.Join(dir, "seed.db")))
	closeApp()
	require.NoError(t, db.Close())
	seed.iavl, err = tmdb.NewPebbleDB("seed", dir)
	require.NoError(t, err)
	t.Cleanup(func() {
		require.NoError(t, seed.iavl.Close())
		require.NoError(t, seed.flat.Close())
	})
	return seed
}

// mbOpen opens the app on db, or on cms when it is set. A database without an
// app gets the test genesis. Every code in pin is held in the VM's memory.
func mbOpen(t *testing.T, db tmdb.DB, cms storetypes.CommitMultiStore,
	decorate func(wasmtypes.WasmEngine) wasmtypes.WasmEngine, pin map[string]sweepArtifact,
) (*app.NibiruApp, func()) {
	t.Helper()
	var engine wasmtypes.WasmEngine
	app.WasmEngineDecorator = func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
		engine = vm
		if decorate != nil {
			return decorate(vm)
		}
		return vm
	}
	defer func() { app.WasmEngineDecorator = nil }()
	var chain *app.NibiruApp
	if pin == nil {
		chain, _ = testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	} else {
		options := []func(*baseapp.BaseApp){baseapp.SetChainID(mbChainID)}
		if cms != nil {
			options = append(options, func(b *baseapp.BaseApp) { b.SetCMS(cms) })
		} else {
			// What a node runs with by default.
			options = append(options, baseapp.SetInterBlockCache(store.NewCommitKVStoreCacheManager()))
		}
		chain = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, options...)
		for name, artifact := range pin {
			checksum := sha256.Sum256(artifact.code)
			require.NoError(t, engine.Pin(checksum[:]), name)
		}
	}
	return chain, engine.Cleanup
}

// mbTime times run and labels its CPU samples, so that a profile of the whole
// test can be cut down with -tagfocus=store=memory -tagignore=phase=commit. CPU counts
// every thread of the process, so it includes garbage collection.
func mbTime(storeName, phase string, run func()) (elapsed mbElapsed) {
	pprof.Do(context.Background(), pprof.Labels("store", storeName, "phase", phase), func(context.Context) {
		cpu, start := mbCPU(), time.Now()
		run()
		elapsed = mbElapsed{Wall: time.Since(start), CPU: mbCPU() - cpu}
	})
	return elapsed
}

func mbCPU() time.Duration {
	var usage syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &usage); err != nil {
		panic(err)
	}
	return time.Duration(usage.Utime.Nano() + usage.Stime.Nano())
}

type mbElapsed struct{ Wall, CPU time.Duration }

type mbSample struct {
	Block  mbElapsed
	Commit *mbElapsed // nil for the Rust host, which commits nothing
	Parts  mbParts
}

// mbRust is a running rust-host. It answers each request with one sample, so
// that its runs alternate with the Go stores.
type mbRust struct {
	in  io.Writer
	out *json.Decoder
}

const mbRustName = "rust-memory"

func mbStartRust(t *testing.T, program, traceDir string) *mbRust {
	t.Helper()
	cmd := exec.Command(program, traceDir, t.TempDir())
	cmd.Stderr = os.Stderr
	in, err := cmd.StdinPipe()
	require.NoError(t, err)
	out, err := cmd.StdoutPipe()
	require.NoError(t, err)
	require.NoError(t, cmd.Start())
	t.Cleanup(func() {
		require.NoError(t, in.Close())
		require.NoError(t, cmd.Wait())
	})
	return &mbRust{in, json.NewDecoder(out)}
}

func (r *mbRust) run(t *testing.T, timed bool) (sample mbSample) {
	t.Helper()
	_, err := fmt.Fprintln(r.in, timed)
	require.NoError(t, err)
	require.NoError(t, r.out.Decode(&sample), "the Rust host failed")
	return sample
}

// mbOpenStore opens the app on a fresh copy of the seed.
func mbOpenStore(t *testing.T, seed mbSeed, name string, artifacts map[string]sweepArtifact,
	decorate func(wasmtypes.WasmEngine) wasmtypes.WasmEngine,
) (*app.NibiruApp, func()) {
	t.Helper()
	dir, err := os.MkdirTemp("", "sample-")
	require.NoError(t, err)
	remove := func() { require.NoError(t, os.RemoveAll(dir)) }
	switch name {
	case "iavl-pebble":
		require.NoError(t, seed.iavl.DB().Checkpoint(filepath.Join(dir, "state.db")))
		db, err := tmdb.NewPebbleDB("state", dir)
		require.NoError(t, err)
		chain, closeApp := mbOpen(t, db, nil, decorate, artifacts)
		return chain, func() { closeApp(); require.NoError(t, db.Close()); remove() }
	case "iavl-memory": // the same tree and hashes, without a disk
		db := tmdb.NewMemDB()
		it, err := seed.iavl.Iterator(nil, nil)
		require.NoError(t, err)
		for ; it.Valid(); it.Next() {
			require.NoError(t, db.Set(bytes.Clone(it.Key()), bytes.Clone(it.Value())))
		}
		require.NoError(t, it.Close())
		chain, closeApp := mbOpen(t, db, nil, decorate, artifacts)
		return chain, func() { closeApp(); remove() }
	case "flat-pebble":
		require.NoError(t, seed.flat.Checkpoint(filepath.Join(dir, "flat")))
		db, err := pebble.Open(filepath.Join(dir, "flat"), &pebble.Options{})
		require.NoError(t, err)
		cms := multi.NewStore(db, log.NewNopLogger())
		chain, closeApp := mbOpen(t, tmdb.NewMemDB(), cms, decorate, artifacts)
		return chain, func() {
			closeApp()
			require.NoError(t, cms.Close())
			require.NoError(t, db.Close())
			remove()
		}
	default:
		cms := memstore.New(seed.height, seed.rows)
		chain, closeApp := mbOpen(t, tmdb.NewMemDB(), cms, decorate, artifacts)
		return chain, func() { closeApp(); remove() }
	}
}

// mbRun executes one block on a fresh copy of the seed. It returns a digest of
// everything the block changed that a user can see.
func mbRun(t *testing.T, seed mbSeed, workload, storeName string, artifacts map[string]sweepArtifact, timed bool, keys *e7Keys) (mbSample, [32]byte, e7Keys) {
	t.Helper()
	timer := &mbTimer{}
	var decorate func(wasmtypes.WasmEngine) wasmtypes.WasmEngine
	if timed {
		decorate = func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			return wasmbench.WrapEngine(wasmvm.BenchRawVM{VM: vm.(*wasmvm.VM)}, timer)
		}
	}
	chain, closeApp := mbOpenStore(t, seed, storeName, artifacts, decorate)
	defer closeApp()
	require.Equal(t, seed.height, chain.LastBlockHeight())
	header := seed.fixture.ctx.BlockHeader()
	header.ChainID = mbChainID

	if workload == "sends" {
		return mbRunSends(t, chain, storeName, seed, header)
	}
	chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
	ctx := chain.NewContext(false, header)
	*timer = mbTimer{} // BeginBlock may have called a contract
	var events []abci.Event
	block := mbTime(storeName, "block", func() {
		events = chain.EndBlocker(ctx, sdk.RequestEndBlock{Height: header.Height}).Events
	})
	parts := timer.mbParts
	parts.Outside = block.Wall - timer.top
	commit := mbTime(storeName, "commit", func() { chain.Commit() })
	sample := mbSample{Block: block, Commit: &commit, Parts: parts}

	require.Equal(t, seed.fixture.want, outcomeStatuses(events))
	fixture := seed.fixture
	fixture.ctx = chain.NewUncachedContext(false, header)
	hashes, collected := hashE7Sweep(t, chain, fixture, events, "interleaved", keys)
	return sample, sha256.Sum256(fmt.Appendf(nil, "%x", hashes)), collected
}

// mbRunSends runs an ordinary block of signed bank sends the way consensus
// does. FinalizeBlock includes the working hash.
func mbRunSends(t *testing.T, chain *app.NibiruApp, storeName string, seed mbSeed, header tmproto.Header) (mbSample, [32]byte, e7Keys) {
	t.Helper()
	server := chain.ABCIServer()
	var res *abci.ResponseFinalizeBlock
	var err error
	block := mbTime(storeName, "block", func() {
		res, err = server.FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
			Txs: seed.txs, Height: header.Height, Time: header.Time, ProposerAddress: header.ProposerAddress, Header: &header,
		})
	})
	require.NoError(t, err)
	commit := mbTime(storeName, "commit", func() {
		_, err = server.Commit(context.Background(), &abci.RequestCommit{})
	})
	require.NoError(t, err)
	require.Len(t, res.TxResults, mbSends)
	require.Empty(t, outcomeStatuses(res.Events), "an ordinary block fills no orders")
	for _, result := range res.TxResults {
		require.Zero(t, result.Code, result.Log)
	}
	res.AppHash = nil // differs by store on purpose
	bz, err := res.Marshal()
	require.NoError(t, err)
	return mbSample{Block: block, Commit: &commit, Parts: mbParts{Outside: block.Wall}}, sha256.Sum256(bz), e7Keys{}
}

// TestMemoryBaseline runs each workload on each store and requires the same
// events, contract state and balances from all of them. It writes samples as
// JSON lines to MB_OUTPUT.
func TestMemoryBaseline(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	warmups, n := mbEnv(t, "MB_WARMUPS", 0), mbEnv(t, "MB_SAMPLES", 1)
	padding := mbEnv(t, "MB_PADDING", 0)
	library, err := wasmbench.LoadedLibWasmVMHash()
	require.NoError(t, err)
	var output *os.File
	if path := os.Getenv("MB_OUTPUT"); path != "" {
		output, err = os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
		require.NoError(t, err)
		defer func() { require.NoError(t, output.Close()) }()
	}
	workloads := []string{"w1", "w2", "w3", "sends"}
	if only := os.Getenv("MB_WORKLOAD"); only != "" {
		workloads = []string{only}
	}
	for _, name := range workloads {
		t.Run(name, func(t *testing.T) {
			t.Chdir(t.TempDir())
			workload := saiSweepWorkloads[0]
			for _, w := range saiSweepWorkloads {
				if w.name == name {
					workload = w
				}
			}
			variants := slices.Clone(mbStores)
			rustHost := os.Getenv("MB_RUST_HOST")
			if name != "sends" { // bank sends make no VM calls to split
				if rustHost != "" {
					variants = append(variants, mbRustName)
				}
				for _, store := range slices.Clone(variants) {
					variants = append(variants, store+"+timer")
				}
			}
			seed := mbPrepare(t, workload, artifacts, padding, name == "sends")
			_, want, keys := mbRun(t, seed, name, "iavl-pebble", artifacts, false, nil)
			var rust *mbRust
			if rustHost != "" && name != "sends" {
				dir := t.TempDir()
				mbTrace(t, seed, dir, artifacts)
				rust = mbStartRust(t, rustHost, dir)
			}
			scanned := map[string]bool{}
			results := wasmbench.RunSamples(variants, warmups, n, func(variant string) mbSample {
				storeName, timed := strings.CutSuffix(variant, "+timer")
				if storeName == mbRustName {
					return rust.run(t, timed)
				}
				// Scan the whole contract state once for each variant. After that,
				// read only the known keys, so a large state stays quick to check.
				known := &keys
				if !scanned[variant] {
					known, scanned[variant] = nil, true
				}
				sample, got, _ := mbRun(t, seed, name, storeName, artifacts, timed, known)
				require.Equal(t, want, got, "%s result differs from IAVL", variant)
				return sample
			})
			for _, variant := range variants {
				if output != nil {
					require.NoError(t, json.NewEncoder(output).Encode(map[string]any{
						"workload": name, "variant": variant, "padding": padding,
						"records": seed.records, "lib_sha256": library, "gomaxprocs": runtime.GOMAXPROCS(0), "samples": results[variant],
					}))
				}
				t.Logf("%s %s: first sample %+v", name, variant, results[variant][0].Block)
			}
		})
	}
}

// mbTrace records the sweep's VM calls for the Rust host.
func mbTrace(t *testing.T, seed mbSeed, dir string, artifacts map[string]sweepArtifact) {
	t.Helper()
	trace := &wasmbench.Trace{}
	chain, closeApp := mbOpenStore(t, seed, "memory", artifacts, trace.Wrap)
	defer closeApp()
	trace.Snapshot = func(q wasmvm.Querier, address string) (wvm.Iterator, int) {
		return replaySnapshot(chain, q, address)
	}
	header := seed.fixture.ctx.BlockHeader()
	header.ChainID = mbChainID
	chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
	trace.Active = true
	chain.EndBlocker(chain.NewContext(false, header), sdk.RequestEndBlock{Height: header.Height})
	trace.Active = false
	require.NoError(t, os.MkdirAll(dir, 0o755))
	file, err := os.Create(filepath.Join(dir, "trace.jsonl"))
	require.NoError(t, err)
	require.NoError(t, trace.Write(file, filepath.Join(dir, "wasm")))
	require.NoError(t, file.Close())
}

func mbEnv(t *testing.T, name string, fallback int) int {
	t.Helper()
	value := os.Getenv(name)
	if value == "" {
		return fallback
	}
	n, err := strconv.Atoi(value)
	require.NoError(t, err, name)
	return n
}
