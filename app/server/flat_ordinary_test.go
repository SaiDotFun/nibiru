//go:build !nibiru_flat_staged

package server

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A validator must not be able to ask for a staged trial.
func TestOrdinaryBuildHasNoStagedTrials(t *testing.T) {
	require.Empty(t, stagedCommands())
	cmd := StartCmd(StartOptions{})
	for _, name := range []string{"flat-shadow", "flat-switch-height", "flat-switch-compare", "flat-old-heights", "flat-store"} {
		require.Nil(t, cmd.Flags().Lookup(name), name)
	}
}
