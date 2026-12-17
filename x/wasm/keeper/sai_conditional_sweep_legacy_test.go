//go:build !wasmbench

package keeper_test

import (
	"os"
	"testing"
)

// TestSaiConditionalSweep replays each scenario 100 times. Use -short for two
// replays per scenario.
func TestSaiConditionalSweep(t *testing.T) {
	dir := os.Getenv("SAI_SWEEP_ARTIFACTS")
	if dir == "" {
		t.Skip("set SAI_SWEEP_ARTIFACTS to the directory containing the Sai Wasm build")
	}
	runSaiConditionalSweep(t, dir)
}
