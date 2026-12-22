package localnet

import (
	"errors"
	"testing"

	"github.com/spf13/cobra"

	"github.com/stretchr/testify/require"
)

func TestSetTxRetryFlags(t *testing.T) {
	require.Equal(t,
		[]string{"send", "--offline=true", "--account-number=7", "--sequence=27"},
		setTxRetryFlags([]string{"send"}, "7", "27"),
	)
	require.Equal(t,
		[]string{"send", "--account-number=7", "--sequence=28", "--offline=true"},
		setTxRetryFlags([]string{"send", "--account-number=6", "--sequence=27"}, "7", "28"),
	)
	require.Equal(t,
		[]string{"send", "--account-number", "8", "--sequence", "29", "--offline=true"},
		setTxRetryFlags([]string{"send", "--account-number", "6", "--sequence", "27"}, "8", "29"),
	)
}

func TestExecTxCmdRetriesOnlySimulationMismatches(t *testing.T) {
	const mismatch = "account sequence mismatch, expected 128, got 127"
	for _, tc := range []struct {
		message  string
		attempts int
	}{
		{"gas simulation with limit 0 failed: " + mismatch, 3},
		{"gas simulation with limit 0 failed: insufficient funds", 1},
		{"broadcast failed: " + mismatch, 1},
	} {
		t.Run(tc.message, func(t *testing.T) {
			failure := errors.New(tc.message)
			attempts := 0
			cmd := &cobra.Command{
				Use: "store", DisableFlagParsing: true, SilenceErrors: true, SilenceUsage: true,
				RunE: func(*cobra.Command, []string) error {
					attempts++
					return failure
				},
			}
			_, err := (CLI{}).ExecTxCmd(cmd, nil, WithTxGas("auto"))
			require.ErrorIs(t, err, failure)
			require.Equal(t, tc.attempts, attempts)
		})
	}
}
