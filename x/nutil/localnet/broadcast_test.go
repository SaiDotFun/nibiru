package localnet

import (
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
)

func TestBroadcastRetriesUnstableGasEstimate(t *testing.T) {
	unstable := errors.New("automatic gas estimate did not stabilize after 4 simulations")
	other := errors.New("connection refused")
	for _, tc := range []struct {
		name      string
		failures  []error
		wantCalls int
		wantErr   error
	}{
		{name: "settles on the last try", failures: []error{unstable, unstable}, wantCalls: 3},
		{name: "never settles", failures: []error{unstable, unstable, unstable, unstable}, wantCalls: 3, wantErr: unstable},
		{name: "other errors may have been sent", failures: []error{other}, wantCalls: 1, wantErr: other},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var cli CLI
			cli.ClientCtx = cli.ClientCtx.WithCodec(app.MakeEncodingConfig().Codec)
			calls := 0
			cmd := &cobra.Command{RunE: func(cmd *cobra.Command, _ []string) error {
				calls++
				if calls <= len(tc.failures) {
					return tc.failures[calls-1]
				}
				_, err := fmt.Fprint(cmd.OutOrStdout(), `{"txhash":"AB"}`)
				return err
			}}
			resp, err := cli.broadcastTx(cmd, []string{}, "test")
			require.Equal(t, tc.wantCalls, calls)
			require.ErrorIs(t, err, tc.wantErr)
			if tc.wantErr == nil {
				require.Equal(t, "AB", resp.TxHash)
			}
		})
	}
}
