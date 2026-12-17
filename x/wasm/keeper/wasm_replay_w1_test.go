//go:build wasmbench && pebbledb && cgo && !nolink_libwasmvm

package keeper_test

import (
	"bufio"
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

func TestWasmReplayW1(t *testing.T) {
	dir := os.Getenv("WASM_REPLAY_W1")
	if dir == "" {
		t.Skip("set WASM_REPLAY_W1 to the trace output directory")
	}
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	trace := &wasmbench.Trace{}
	timer := &wasmbench.Timer{}
	libHash, err := wasmbench.LoadedLibWasmVMHash()
	require.NoError(t, err)

	if os.Getenv("WASM_REPLAY_STREAM") == "1" {
		printReplayJSON(t, "REPLAY_READY", libHash)
		input := bufio.NewScanner(os.Stdin)
		for input.Scan() {
			require.Equal(t, "go", input.Text())
			workload := saiSweepWorkloads[0]
			sample := replayW1Sample(t, artifacts, timer.Wrap)
			*timer = wasmbench.Timer{}
			measurement, hashes := measureSaiSweep(t, sample, workload)
			sample.close()
			printReplayJSON(t, "REPLAY_SAMPLE", struct {
				*wasmbench.Timer
				Hashes     map[string]string `json:"hashes"`
				EndBlockNS int64             `json:"endblock_ns"`
			}{timer, replayHashes(hashes), measurement.wall.Nanoseconds()})
		}
		require.NoError(t, input.Err())
		return
	}

	workload := saiSweepWorkloads[0]
	plainSample := replayW1Sample(t, artifacts, nil)
	_, plain := measureSaiSweep(t, plainSample, workload)
	plainSample.close()

	traced := replayW1Sample(t, artifacts, trace.Wrap)
	trace.Snapshot = func(querier wasmvm.Querier, address string) (wvm.Iterator, int) {
		return replaySnapshot(traced.chain, querier, address)
	}
	trace.Active = true
	_, actual := measureSaiSweep(t, traced, workload)
	trace.Active = false
	require.Equal(t, plain, actual)

	require.NoError(t, os.MkdirAll(dir, 0o755))
	file, err := os.Create(filepath.Join(dir, "trace.jsonl"))
	require.NoError(t, err)
	digest := sha256.New()
	require.NoError(t, trace.Write(io.MultiWriter(file, digest), filepath.Join(dir, "wasm")))
	require.NoError(t, file.Close())
	printReplayJSON(t, "REPLAY_GATE", struct {
		Hashes      map[string]string `json:"hashes"`
		TraceSHA256 string            `json:"trace_sha256"`
		LibSHA256   string            `json:"lib_sha256"`
	}{replayHashes(actual), fmt.Sprintf("%x", digest.Sum(nil)), libHash})
}

func replayW1Sample(t *testing.T, artifacts map[string]sweepArtifact, decorate func(wasmtypes.WasmEngine) wasmtypes.WasmEngine) saiSweepSample {
	t.Helper()
	previous := app.WasmEngineDecorator
	defer func() { app.WasmEngineDecorator = previous }()
	app.WasmEngineDecorator = decorate
	return newSaiSweepSample(t, artifacts, saiSweepWorkloads[0], sweepPebble)
}

func replayHashes(hashes saiSweepHashes) map[string]string {
	return map[string]string{
		"events":      fmt.Sprintf("%x", hashes.Events),
		"perp":        fmt.Sprintf("%x", hashes.Perp),
		"vault":       fmt.Sprintf("%x", hashes.Vault),
		"trader_bank": fmt.Sprintf("%x", hashes.Trader),
	}
}

func printReplayJSON(t *testing.T, prefix string, value any) {
	data, err := json.Marshal(value)
	require.NoError(t, err)
	fmt.Printf("%s %s\n", prefix, data)
}
