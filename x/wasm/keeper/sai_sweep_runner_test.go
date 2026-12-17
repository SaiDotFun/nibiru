//go:build wasmbench

package keeper_test

import (
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
)

type saiSweepMeasurement struct {
	wall, cpu, commit time.Duration
	gas               uint64
}

func sweepStores(t *testing.T) []string {
	t.Helper()
	switch store := os.Getenv("SAI_SWEEP_STORE"); store {
	case "":
		return []string{sweepPebble, sweepMemory}
	case sweepPebble, sweepMemory:
		return []string{store}
	default:
		t.Fatalf("SAI_SWEEP_STORE must be %s or %s, got %q", sweepPebble, sweepMemory, store)
		return nil
	}
}

func measureSaiSweep(t *testing.T, sample saiSweepSample, workload saiSweepWorkload) (saiSweepMeasurement, saiSweepHashes) {
	return measureSaiSweepWith(t, sample, workload, func(run func()) time.Duration {
		start := time.Now()
		run()
		return time.Since(start)
	})
}

func measureSaiSweepWith(t *testing.T, sample saiSweepSample, workload saiSweepWorkload, measure func(func()) time.Duration) (saiSweepMeasurement, saiSweepHashes) {
	t.Helper()
	chain, fixture := sample.chain, sample.fixture
	meter := &sweepGasMeter{GasMeter: sdk.NewInfiniteGasMeter()}
	fixture.ctx = fixture.ctx.WithGasMeter(meter)
	var before, after syscall.Rusage
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &before))
	var events []abci.Event
	wall := measure(func() {
		events = chain.EndBlocker(fixture.ctx, sdk.RequestEndBlock{Height: fixture.ctx.BlockHeight()}).Events
	})
	require.NoError(t, syscall.Getrusage(syscall.RUSAGE_SELF, &after))
	cpu := time.Duration(after.Utime.Nano() + after.Stime.Nano() - before.Utime.Nano() - before.Stime.Nano())
	gas := meter.GasConsumed()

	require.Equal(t, fixture.want, outcomeStatuses(events))
	children := 1
	if workload.reject {
		children += len(fixture.want)
	}
	require.Len(t, meter.children, children)

	// Include the legacy replay cache write in the commit phase.
	start := time.Now()
	if sample.flush != nil {
		sample.flush()
	}
	chain.Commit()
	commit := time.Since(start)
	sample.fixture.ctx = chain.NewUncachedContext(false, fixture.ctx.BlockHeader())
	return saiSweepMeasurement{wall: wall, cpu: cpu, commit: commit, gas: gas}, hashSaiSweep(t, sample, events)
}

func TestSaiConditionalSweep(t *testing.T) {
	dir := os.Getenv("SAI_SWEEP_LEGACY_ARTIFACTS")
	if dir == "" {
		t.Skip("set SAI_SWEEP_LEGACY_ARTIFACTS to run the original event suite with its Perp build")
	}
	runSaiConditionalSweep(t, dir)
}

// TestSaiSharedExecutorComparison replays the synthetic book against the
// supplied Perp build. Set WBB_OUTPUT on Homebox to write the full baseline.
func TestSaiSharedExecutorComparison(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	require.NoError(t, checkSaiSweepArtifacts(artifacts))
	stores := sweepStores(t)
	warmups, n := 0, 1
	path := os.Getenv("WBB_OUTPUT")
	var output *os.File
	var metadata wasmbench.Record
	if path != "" {
		warmups, n = 5, 30
		var err error
		metadata = baselineMetadata(t, artifacts)
		output, err = os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
		require.NoError(t, err)
		defer func() { require.NoError(t, output.Close()) }()
	}
	for _, workload := range saiSweepWorkloads {
		t.Run(workload.name, func(t *testing.T) {
			expected, ok := saiSweepResultPins[workload.name]
			require.True(t, ok, "missing baseline hashes for %s", workload.name)
			gas := make(map[string]uint64)
			results := wasmbench.RunSamples(stores, warmups, n, func(store string) saiSweepMeasurement {
				sample := newSaiSweepSample(t, artifacts, workload, store)
				defer sample.close()
				measurement, hashes := measureSaiSweep(t, sample, workload)
				require.Equal(t, expected[0], fmt.Sprintf("%x", hashes.Events), "%s ordered events", store)
				require.Equal(t, expected[1], fmt.Sprintf("%x", hashes.Perp), "%s Perp state", store)
				require.Equal(t, expected[2], fmt.Sprintf("%x", hashes.Vault), "%s Vault state", store)
				require.Equal(t, saiSweepTraderPin, fmt.Sprintf("%x", hashes.Trader), "%s trader balance", store)
				if initial, ok := gas[store]; ok {
					require.Equal(t, initial, measurement.gas, "SDK gas for %s", store)
				} else {
					gas[store] = measurement.gas
					t.Logf("store=%s events=%x perp=%x vault=%x trader=%x", store, hashes.Events, hashes.Perp, hashes.Vault, hashes.Trader)
				}
				return measurement
			})
			if output != nil {
				record := metadata
				record.Workload = workload.name
				for _, store := range stores {
					record.Variant = store
					writeSweepMeasurements(t, output, record, results[store])
				}
			}
		})
	}
}

func baselineMetadata(t *testing.T, artifacts map[string]sweepArtifact) wasmbench.Record {
	t.Helper()
	readEnv := func(name string) string {
		t.Helper()
		value := os.Getenv(name)
		require.NotEmpty(t, value, "set %s when writing timed benchmark records", name)
		return value
	}
	host, err := os.Hostname()
	require.NoError(t, err)
	require.Contains(t, []string{"homebox", "ud-alienware-x14r2"}, host, "record timed samples on Homebox")
	require.Equal(t, "amd64", runtime.GOARCH)
	governor, err := os.ReadFile("/sys/devices/system/cpu/cpu0/cpufreq/scaling_governor")
	require.NoError(t, err)
	libHash, err := wasmbench.LoadedLibWasmVMHash()
	require.NoError(t, err)
	hashes := make(map[string]string, len(artifacts))
	for name, artifact := range artifacts {
		hashes[name+".wasm"] = artifact.sha256
	}
	return wasmbench.Record{
		Experiment: "e0", Lane: "l0", Machine: "homebox", Arch: "x86_64",
		Governor:  strings.TrimSpace(string(governor)),
		Artifacts: hashes, LibSHA256: libHash,
		Commits:     map[string]string{"nibiru": readEnv("WBB_NIBIRU_COMMIT"), "sai_perps": saiSweepPerpsRevision},
		Command:     readEnv("WBB_COMMAND"),
		Provisional: os.Getenv("WBB_QUIET_WINDOW") != "1",
	}
}

func writeSweepMeasurements(t *testing.T, output *os.File, record wasmbench.Record, values []saiSweepMeasurement) {
	t.Helper()
	load, err := os.ReadFile("/proc/loadavg")
	require.NoError(t, err)
	record.Load1, err = strconv.ParseFloat(strings.Fields(string(load))[0], 64)
	require.NoError(t, err)
	record.At = time.Now().UTC()
	ms := func(d time.Duration) float64 { return float64(d) / float64(time.Millisecond) }
	for _, metric := range []struct {
		name, unit string
		value      func(saiSweepMeasurement) float64
	}{
		{"wall_ms", "ms", func(m saiSweepMeasurement) float64 { return ms(m.wall) }},
		{"cpu_ms", "ms", func(m saiSweepMeasurement) float64 { return ms(m.cpu) }},
		{"sdk_gas", "gas", func(m saiSweepMeasurement) float64 { return float64(m.gas) }},
		{"commit_ms", "ms", func(m saiSweepMeasurement) float64 { return ms(m.commit) }},
	} {
		samples := make([]float64, len(values))
		for i, value := range values {
			samples[i] = metric.value(value)
		}
		record.Metric, record.Unit = metric.name, metric.unit
		require.NoError(t, wasmbench.WriteRecord(output, record, samples))
	}
}
