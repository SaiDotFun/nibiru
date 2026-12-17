//go:build wasmbench && cgo

package keeper_test

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestSaiSweepDose runs the E4 controls and dose arms over committed Pebble state.
// Set WBB_OUTPUT on Homebox to run the full matrix and retain the samples.
func TestSaiSweepDose(t *testing.T) {
	artifacts := loadSweepArtifacts(t, saiSweepArtifactDir(t))
	workload := saiSweepWorkloads[0]
	require.Equal(t, "w1", workload.name)
	variants := []string{"plain", "dose-zero"}
	doses := map[string]wasmbench.Dose{"dose-zero": {}}
	for _, k := range []int{1, 2, 4, 8, 16} {
		trip, valueCopy := fmt.Sprintf("round-trip-k%d", k), fmt.Sprintf("value-copy-k%d", k)
		variants = append(variants, trip, valueCopy)
		doses[trip] = wasmbench.Dose{RoundTrips: k}
		doses[valueCopy] = wasmbench.Dose{ValueCopies: k}
	}

	measure := func(dose *wasmbench.Dose) (saiSweepMeasurement, saiSweepHashes) {
		previous := app.WasmEngineDecorator
		defer func() { app.WasmEngineDecorator = previous }()
		var toggle sweepDoseSwitch
		if dose != nil {
			app.WasmEngineDecorator = func(engine wasmtypes.WasmEngine) wasmtypes.WasmEngine {
				return wasmbench.WrapEngine(engine, &toggle)
			}
		}
		sample := newSaiSweepSample(t, artifacts, workload, sweepPebble)
		defer sample.close()
		toggle.dose = dose
		return measureSaiSweep(t, sample, workload)
	}

	plain, expected := measure(nil)
	t.Logf("events=%x perp=%x vault=%x trader=%x", expected.Events, expected.Perp, expected.Vault, expected.Trader)
	var counts wasmbench.DoseCounts
	counted, hashes := measure(&wasmbench.Dose{Counts: &counts})
	require.Equal(t, expected, hashes, "counting control")
	require.Equal(t, plain.gas, counted.gas, "counting control")
	require.Positive(t, counts.Operations)
	require.Positive(t, counts.Values)
	t.Logf("dose counts operations=%d nonempty_values=%d", counts.Operations, counts.Values)

	warmups, n := 0, 1
	path := os.Getenv("WBB_OUTPUT")
	var record wasmbench.Record
	if path != "" {
		warmups, n = 5, 30
		record = baselineMetadata(t, artifacts)
		record.Experiment, record.Lane, record.Workload = "e4", "l4", workload.name
	}
	results := wasmbench.RunSamples(variants, warmups, n, func(variant string) saiSweepMeasurement {
		var dose *wasmbench.Dose
		if configured, ok := doses[variant]; ok {
			dose = &configured
		}
		measurement, actual := measure(dose)
		require.Equal(t, expected, actual, "event and state hashes for %s", variant)
		require.Equal(t, plain.gas, measurement.gas, "SDK gas for %s", variant)
		return measurement
	})
	if path != "" {
		output, err := os.Create(path)
		require.NoError(t, err)
		defer func() { require.NoError(t, output.Close()) }()
		for _, variant := range variants {
			record.Variant = variant
			writeSweepMeasurements(t, output, record, results[variant])
		}
	}
}

// Keep doses off during fixture setup, including the committed-state BeginBlock.
type sweepDoseSwitch struct {
	dose *wasmbench.Dose
}

func (s *sweepDoseSwitch) Before(call wasmbench.Call, cb wasmbench.Callbacks) (wasmbench.Callbacks, func(any, uint64, error)) {
	if s.dose == nil {
		return cb, nil
	}
	return s.dose.Before(call, cb)
}
