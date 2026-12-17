//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	knobSeedKeys = 10_000
	knobWarmups  = 5
	knobSamples  = 30
)

type knobs struct {
	Reads     int `json:"reads,omitempty"`
	Writes    int `json:"writes,omitempty"`
	Removes   int `json:"removes,omitempty"`
	Has       int `json:"has,omitempty"`
	Ranges    int `json:"ranges,omitempty"`
	Steps     int `json:"steps,omitempty"`
	ValueSize int `json:"value_bytes,omitempty"`
	Compute   int `json:"compute,omitempty"`
	JSONBytes int `json:"json_bytes,omitempty"`
}

type knobFixture struct {
	addr      sdk.AccAddress
	artifact  string
	valueSize int
}

type knobCell struct {
	name    string
	fixture knobFixture
	knobs   knobs
}

type knobCounts struct {
	Reads     int    `json:"reads"`
	ReadBytes int    `json:"read_bytes"`
	Writes    int    `json:"writes"`
	Removes   int    `json:"removes"`
	Has       int    `json:"has"`
	Ranges    int    `json:"ranges"`
	Steps     int    `json:"steps"`
	KeySum    uint64 `json:"key_sum"`
	Compute   int    `json:"compute"`
	Checksum  uint32 `json:"checksum"`
	JSONBytes int    `json:"json_bytes"`
}

type knobRecord struct {
	wasmbench.Record
	Store       string `json:"store"`
	ValueSize   int    `json:"seed_value_bytes"`
	SeedKeys    int    `json:"seed_keys"`
	Knobs       knobs  `json:"knobs"`
	Crossings   int    `json:"storage_crossings"`
	SDKGas      uint64 `json:"sdk_gas"`
	ComputeHint int    `json:"target_compute_us,omitempty"`
}

// The optional replay build supplies the E5 recorder.
var newKnobReplay func(*testing.T, func() *app.NibiruApp) (
	func(wasmtypes.WasmEngine) wasmtypes.WasmEngine, func(int, [32]byte, func()),
)

func TestKnobDensity(t *testing.T) {
	dir := os.Getenv("WBB_KNOB_ARTIFACTS")
	if dir == "" {
		t.Skip("set WBB_KNOB_ARTIFACTS to deploy the knob contracts")
	}
	out := os.Getenv("WBB_KNOB_JSONL")
	replayInput := os.Getenv("WBB_KNOB_REPLAY_INPUT")
	store := os.Getenv("WBB_KNOB_STORE")
	if store == "" {
		store = sweepPebble
		if out == "" && replayInput == "" {
			store = sweepMemory
		}
	}
	t.Chdir(t.TempDir())
	var db tmdb.DB
	switch store {
	case sweepPebble:
		var err error
		db, err = tmdb.NewDB("knob", tmdb.PebbleDBBackend, t.TempDir())
		require.NoError(t, err, "build with -tags wasmbench,pebbledb")
	case sweepMemory:
		db = tmdb.NewMemDB()
	default:
		t.Fatalf("unknown knob store %q", store)
	}
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	var chain *app.NibiruApp
	var decorate func(wasmtypes.WasmEngine) wasmtypes.WasmEngine
	var traceCell func(int, [32]byte, func())
	if replayInput != "" {
		require.NotNil(t, newKnobReplay, "build with the knob_replay tag and the E5 recorder")
		require.Empty(t, out, "trace capture and timing are separate")
		decorate, traceCell = newKnobReplay(t, func() *app.NibiruApp { return chain })
	}
	func() {
		previous := app.WasmEngineDecorator
		defer func() { app.WasmEngineDecorator = previous }()
		app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			t.Cleanup(engine.Cleanup)
			if decorate != nil {
				return decorate(engine)
			}
			return engine
		}
		chain, _ = testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	}()
	setup := testapp.NewContext(chain)
	setuper := keeper.NewGovPermissionKeeper(chain.WasmKeeper)
	deployer := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	sizes := []int{1, 32, 1024, 16384}
	seedKeys := knobSeedKeys
	if out == "" && replayInput == "" {
		sizes = []int{32}
		seedKeys = 8
	}
	fixtures := make(map[string]map[int]knobFixture)
	hashes := make(map[string]string)
	for _, file := range []string{"knob.wasm", "knob-key-only.wasm"} {
		raw, err := os.ReadFile(filepath.Join(dir, file))
		require.NoError(t, err)
		codeID, hash, err := setuper.Create(setup, deployer, raw, nil)
		require.NoError(t, err)
		require.Equal(t, fmt.Sprintf("%x", sha256.Sum256(raw)), fmt.Sprintf("%x", hash))
		hashes[file] = fmt.Sprintf("%x", hash)
		require.NoError(t, setuper.PinCode(setup, codeID))
		fixtures[file] = make(map[int]knobFixture)
		for _, size := range sizes {
			if file == "knob-key-only.wasm" && size == 1 {
				continue
			}
			msg := fmt.Appendf(nil, `{"keys":%d,"value_bytes":%d}`, seedKeys, size)
			addr, _, err := setuper.Instantiate(setup, codeID, deployer, nil, msg, "knob", nil)
			require.NoError(t, err)
			fixtures[file][size] = knobFixture{addr, file, size}
		}
	}
	if store == sweepPebble {
		chain.Commit()
		require.EqualValues(t, 1, chain.LastBlockHeight())
		header := setup.BlockHeader()
		header.Height = chain.LastBlockHeight() + 1
		chain.BeginBlock(sdk.RequestBeginBlock{Header: header})
		// Each sample creates its own cache directly over the committed multistore.
		setup = chain.NewUncachedContext(false, header)
	}
	base := fixtures["knob.wasm"]
	keysOnly := fixtures["knob-key-only.wasm"]
	sample := func(cell knobCell, msg []byte) ([]byte, float64, uint64) {
		ctx, _ := setup.CacheContext()
		ctx = ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
		start := time.Now()
		data, err := chain.WasmKeeper.Sudo(ctx, cell.fixture.addr, msg)
		ms := float64(time.Since(start)) / float64(time.Millisecond)
		require.NoError(t, err, "%s %+v", cell.name, cell.knobs)
		return data, ms, ctx.GasMeter().GasConsumed()
	}
	smoke := knobCell{"all-knobs", base[32], knobs{
		Reads: 4, Writes: 4, Removes: 4, Has: 4, Ranges: 2, Steps: 5,
		ValueSize: 32, Compute: 17, JSONBytes: 1024,
	}}
	msg, err := json.Marshal(smoke.knobs)
	require.NoError(t, err)
	for _, fixture := range []knobFixture{base[32], keysOnly[32], base[32]} {
		smoke.fixture = fixture
		data, _, _ := sample(smoke, msg)
		checkKnobCounts(t, data, expectedKnobCounts(smoke))
	}
	if replayInput != "" {
		f, err := os.Open(replayInput)
		require.NoError(t, err)
		defer func() { require.NoError(t, f.Close()) }()
		decoder := json.NewDecoder(f)
		var i int
		for ; ; i++ {
			var raw json.RawMessage
			err := decoder.Decode(&raw)
			if err == io.EOF {
				break
			}
			require.NoError(t, err)
			var row knobRecord
			require.NoError(t, json.Unmarshal(raw, &row))
			require.Equal(t, "e6", row.Experiment)
			require.Equal(t, store, row.Store)
			require.Equal(t, seedKeys, row.SeedKeys)
			require.Len(t, row.Artifacts, 1)
			for artifact, hash := range row.Artifacts {
				require.Equal(t, hashes[artifact], hash)
				fixture, ok := fixtures[artifact][row.ValueSize]
				require.True(t, ok)
				cell := knobCell{row.Variant, fixture, row.Knobs}
				msg, err := json.Marshal(cell.knobs)
				require.NoError(t, err)
				traceCell(i, sha256.Sum256(raw), func() {
					data, _, gas := sample(cell, msg)
					checkKnobCounts(t, data, expectedKnobCounts(cell))
					require.Equal(t, row.SDKGas, gas)
				})
			}
		}
		require.Positive(t, i)
		t.Logf("traced %d E6 grid cells with matching counts and SDK gas", i)
		return
	}
	if out == "" {
		return
	}

	host, err := os.Hostname()
	require.NoError(t, err)
	require.Contains(t, []string{"homebox", "ud-alienware-x14r2"}, host)
	require.Equal(t, "amd64", runtime.GOARCH)
	commit := os.Getenv("WBB_KNOB_COMMIT")
	require.Regexp(t, `^[0-9a-f]{40}$`, commit)
	libSHA256 := knobHash(t, os.Getenv("WBB_KNOB_LIB"))
	governor := strings.TrimSpace(readKnobFile(t, "/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor"))
	var records []knobRecord
	recordGroup := func(workload string, computeHint int, cells []knobCell) {
		at := time.Now().UTC()
		load, err := os.ReadFile("/proc/loadavg")
		require.NoError(t, err)
		load1, err := strconv.ParseFloat(strings.Fields(string(load))[0], 64)
		require.NoError(t, err)
		group := make([]knobRecord, len(cells))
		ids := make([]string, len(cells))
		msgs := make([][]byte, len(cells))
		expected := make([]knobCounts, len(cells))
		for i, cell := range cells {
			ids[i] = strconv.Itoa(i)
			msgs[i], err = json.Marshal(cell.knobs)
			require.NoError(t, err)
			expected[i] = expectedKnobCounts(cell)
			k := cell.knobs
			group[i] = knobRecord{
				Record: wasmbench.Record{
					Schema: "wbb/v1", Experiment: "e6", Lane: "l6",
					Workload: workload, Variant: cell.name, Metric: "wall_ms", Unit: "ms",
					Machine: "homebox", Arch: "x86_64", At: at, Load1: load1,
					Governor: governor, LibSHA256: libSHA256,
					Commits:   map[string]string{"nibiru": commit},
					Artifacts: map[string]string{cell.fixture.artifact: hashes[cell.fixture.artifact]},
					Command: "flock /tmp/boundary-bench-timing.lock taskset -c 0,2,4,6 env GOMAXPROCS=4 " +
						fmt.Sprintf("WBB_KNOB_ARTIFACTS=%q WBB_KNOB_LIB=%q WBB_KNOB_COMMIT=%s WBB_KNOB_STORE=%s WBB_KNOB_JSONL=%q ",
							dir, os.Getenv("WBB_KNOB_LIB"), commit, store, out) + strings.Join(os.Args, " "),
				},
				Store: store, ValueSize: cell.fixture.valueSize, SeedKeys: seedKeys, Knobs: k, ComputeHint: computeHint,
				Crossings: k.Reads + k.Writes + k.Removes + k.Has + k.Ranges*(1+k.Steps),
			}
		}
		gasByCell := make(map[string]uint64, len(cells))
		results := wasmbench.RunSamples(ids, knobWarmups, knobSamples, func(id string) float64 {
			i, err := strconv.Atoi(id)
			require.NoError(t, err)
			data, ms, gas := sample(cells[i], msgs[i])
			checkKnobCounts(t, data, expected[i])
			if initial, ok := gasByCell[id]; ok {
				require.Equal(t, initial, gas)
			} else {
				gasByCell[id] = gas
			}
			return ms
		})
		for i, id := range ids {
			group[i].N = knobSamples
			group[i].Samples = results[id]
			group[i].SDKGas = gasByCell[id]
			group[i].Min, group[i].Median, group[i].Max = knobSummary(group[i].Samples)
		}
		records = append(records, group...)
		t.Logf("measured %s (%d µs target compute), %d cells", workload, computeHint, len(cells))
	}

	targets := []int{0, 100, 1000, 10_000, 100_000}
	iterations := []int{0}
	measure := func(n int) float64 {
		cell := knobCell{"calibrate", base[32], knobs{Compute: n}}
		msg, err := json.Marshal(cell.knobs)
		require.NoError(t, err)
		var times []float64
		for i := range 10 {
			_, ms, _ := sample(cell, msg)
			if i >= knobWarmups {
				times = append(times, ms)
			}
		}
		_, median, _ := knobSummary(times)
		return median
	}
	zero := measure(0)
	const pilotIterations = 1_000_000
	perIterationMS := (measure(pilotIterations) - zero) / pilotIterations
	require.Positive(t, perIterationMS)
	for _, target := range targets[1:] {
		iterations = append(iterations, max(1, int(float64(target)/1000/perIterationMS)))
	}

	for _, size := range sizes[1:] {
		for i, compute := range iterations {
			var cells []knobCell
			for _, reads := range []int{0, 10, 100, 1_000, 10_000} {
				cells = append(cells, knobCell{"go-read", base[size], knobs{Reads: reads, Compute: compute}})
			}
			recordGroup("density", targets[i], cells)
		}
		for _, steps := range []int{0, 1, 8, 32, 128, 512} {
			recordGroup("range", 0, []knobCell{
				{"go-next", base[size], knobs{Ranges: 16, Steps: steps}},
				{"go-next-key", keysOnly[size], knobs{Ranges: 16, Steps: steps}},
			})
		}
	}
	const lookups = 1_000
	existence := []knobCell{{"go-read", base[1], knobs{Reads: lookups}}}
	for _, size := range sizes {
		existence = append(existence, knobCell{"go-has", base[size], knobs{Has: lookups}})
		if size > 1 {
			existence = append(existence, knobCell{"go-read", base[size], knobs{Reads: lookups}})
		}
	}
	recordGroup("existence", 0, existence)

	f, err := os.Create(out)
	require.NoError(t, err)
	encoder := json.NewEncoder(f)
	for _, record := range records {
		require.NoError(t, encoder.Encode(record))
	}
	require.NoError(t, f.Close())
}

func expectedKnobCounts(cell knobCell) knobCounts {
	k := cell.knobs
	checksum := uint32(1)
	for range k.Compute {
		checksum ^= checksum << 13
		checksum ^= checksum >> 17
		checksum ^= checksum << 5
	}
	var keySum uint64
	for i := range k.Steps {
		keySum += uint64(i % 256)
	}
	return knobCounts{
		Reads: k.Reads, ReadBytes: k.Reads * cell.fixture.valueSize,
		Writes: k.Writes, Removes: k.Removes, Has: k.Has,
		Ranges: k.Ranges, Steps: k.Ranges * k.Steps, KeySum: uint64(k.Ranges) * keySum,
		Compute: k.Compute, Checksum: checksum, JSONBytes: k.JSONBytes,
	}
}

func checkKnobCounts(t *testing.T, data []byte, want knobCounts) {
	t.Helper()
	var got knobCounts
	require.NoError(t, json.Unmarshal(data, &got))
	require.Equal(t, want, got)
}

func knobSummary(samples []float64) (min, median, max float64) {
	ordered := slices.Clone(samples)
	slices.Sort(ordered)
	return ordered[0], (ordered[(len(ordered)-1)/2] + ordered[len(ordered)/2]) / 2, ordered[len(ordered)-1]
}

func readKnobFile(t *testing.T, path string) string {
	t.Helper()
	content, err := os.ReadFile(path)
	require.NoError(t, err)
	return string(content)
}

func knobHash(t *testing.T, path string) string {
	t.Helper()
	return fmt.Sprintf("%x", sha256.Sum256([]byte(readKnobFile(t, path))))
}
