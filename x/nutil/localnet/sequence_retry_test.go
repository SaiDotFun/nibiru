package localnet

import (
	"errors"
	"fmt"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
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

// A sequence mismatch during --gas=auto simulation reruns the same online
// command with the sequence the node expects.
func TestExecTxCmdRetriesSimulationSequenceMismatch(t *testing.T) {
	var calls [][]string
	var seqs []uint64
	cmd := &cobra.Command{
		Use:                "store",
		DisableFlagParsing: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			calls = append(calls, args)
			_, seq, err := client.GetClientContextFromCmd(cmd).AccountRetriever.GetAccountNumberSequence(client.Context{}, nil)
			if err != nil {
				return err
			}
			seqs = append(seqs, seq)
			if len(calls) == 1 {
				return errors.New("gas simulation with limit 0 failed: rpc error: code = Unknown desc = " +
					"account sequence mismatch, expected 12, got 11: incorrect account sequence")
			}
			_, err = fmt.Fprint(cmd.OutOrStdout(), `{"code":0}`)
			return err
		},
	}
	cli := CLI{
		ClientCtx: client.Context{}.
			WithCodec(app.MakeEncodingConfig().Codec).
			WithAccountRetriever(client.MockAccountRetriever{ReturnAccNum: 3, ReturnAccSeq: 11}),
		FromName: KeyName,
		NodeURI:  NodeURI,
		TxFee:    TxFeeDefault,
		TxGas:    "auto",
	}

	resp, err := cli.ExecTxCmd(cmd, []string{"contract.wasm"})
	require.NoError(t, err)
	require.Zero(t, resp.Code)
	require.Equal(t, []uint64{11, 12}, seqs)
	require.Equal(t, calls[0], calls[1])
	require.Contains(t, calls[1], "--gas=auto")
}
