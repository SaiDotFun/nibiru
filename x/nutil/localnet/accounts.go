package localnet

import (
	"encoding/hex"
	"errors"
	"fmt"
	"sync"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keyring"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/eth/crypto/hd"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
)

// signer is the local sequence of an account that only this process uses.
type signer struct {
	mu       sync.Mutex
	known    bool // false until read from the chain
	number   uint64
	sequence uint64
}

// NewAccounts creates n accounts, funds each with coins in one transaction
// from c, and returns a CLI that signs as each account. The CLIs share the
// connections of c, so close only c.
func (c CLI) NewAccounts(n int, coins sdk.Coins) ([]CLI, error) {
	if n <= 0 {
		return nil, fmt.Errorf("account count must be positive, got %d", n)
	}
	accounts := make([]CLI, n)
	outputs := make([]banktypes.Output, n)
	for i := range accounts {
		account := evmtest.NewEthPrivAcc()
		name := account.NibiruAddr.String()
		kb := keyring.NewInMemory(c.ClientCtx.Codec, hd.EthSecp256k1Option())
		if err := kb.ImportPrivKeyHex(name, hex.EncodeToString(account.PrivKey.Bytes()), string(hd.EthSecp256k1Type)); err != nil {
			return nil, fmt.Errorf("import localnet account: %w", err)
		}
		cli := c
		cli.FromName = name
		cli.FromAddr = account.NibiruAddr
		cli.Account = account
		cli.signer = new(signer)
		cli.ClientCtx = c.ClientCtx.WithKeyring(kb).WithFromName(name).WithFromAddress(account.NibiruAddr)
		accounts[i] = cli
		outputs[i] = banktypes.NewOutput(account.NibiruAddr, coins)
	}
	total := coins.MulInt(sdk.NewInt(int64(n)))
	msg := banktypes.NewMsgMultiSend([]banktypes.Input{banktypes.NewInput(c.FromAddr, total)}, outputs)
	if _, err := c.ExecTxCmd(NewMsgTxCmd(msg), nil, WithTxGas(flags.GasFlagAuto), WithTxGasAdjustment("1.5")); err != nil {
		return nil, fmt.Errorf("fund %d localnet accounts: %w", n, err)
	}
	return accounts, nil
}

// NewMsgTxCmd returns a command that sends msgs in one transaction, for use
// with [CLI.ExecTxCmd] and [CLI.Broadcast].
func NewMsgTxCmd(msgs ...sdk.Msg) *cobra.Command {
	cmd := &cobra.Command{
		Use: "msgs",
		RunE: func(cmd *cobra.Command, _ []string) error {
			clientCtx, err := client.GetClientTxContext(cmd)
			if err != nil {
				return err
			}
			return tx.GenerateOrBroadcastTxCLI(clientCtx, cmd.Flags(), msgs...)
		},
	}
	flags.AddTxFlagsToCmd(cmd)
	return cmd
}

// Broadcast sends a transaction from an account made by [CLI.NewAccounts] and
// returns its hash once CheckTx accepts it. Pass the hashes of independent
// transactions to [CLI.WaitForTxs] together.
func (c CLI) Broadcast(cmd *cobra.Command, args []string, opts ...TxOption) (string, error) {
	if c.signer == nil {
		return "", errors.New("the shared validator must hold its lock through delivery: use ExecTxCmd or ExecTxBatch")
	}
	resp, err := c.broadcastOwn(cmd, args, opts...)
	if err != nil {
		return "", err
	}
	if resp.Code != 0 || resp.TxHash == "" {
		return "", fmt.Errorf("tx failed for %s with code %d, hash %q: %s", c.RenderTxCmd(cmd, args, opts...), resp.Code, resp.TxHash, resp.RawLog)
	}
	return resp.TxHash, nil
}

func (c CLI) broadcastOwn(cmd *cobra.Command, args []string, opts ...TxOption) (*sdk.TxResponse, error) {
	return c.signer.send(func() (uint64, uint64, error) {
		return c.ClientCtx.AccountRetriever.GetAccountNumberSequence(c.ClientCtx, c.FromAddr)
	}, func(number, sequence uint64) (*sdk.TxResponse, error) {
		// The sequence flags only work offline, which rules out gas estimation
		// and commands that query. The retriever works in both modes.
		local := c
		local.ClientCtx = c.ClientCtx.WithAccountRetriever(localSequence{c.ClientCtx.AccountRetriever, number, sequence})
		return local.broadcastTx(cmd, c.txArgs(args, opts...), c.RenderTxCmd(cmd, args, opts...))
	})
}

// localSequence answers sequence lookups without asking the chain, whose
// committed sequence is behind while transactions are pending.
type localSequence struct {
	client.AccountRetriever
	number, sequence uint64
}

func (l localSequence) GetAccountNumberSequence(client.Context, sdk.AccAddress) (uint64, uint64, error) {
	return l.number, l.sequence, nil
}

// send broadcasts with the local sequence and advances it when CheckTx accepts
// the transaction. An EVM transaction from the same account, or an earlier
// failure in the ante handler, makes the local sequence wrong. The node then
// reports the one it expects, counting pending transactions, and send signs
// again once with that.
func (s *signer) send(
	read func() (number, sequence uint64, err error),
	broadcast func(number, sequence uint64) (*sdk.TxResponse, error),
) (*sdk.TxResponse, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.known {
		number, sequence, err := read()
		if err != nil {
			return nil, fmt.Errorf("query signer: %w", err)
		}
		s.number, s.sequence, s.known = number, sequence, true
	}
	resp, err := broadcast(s.number, s.sequence)
	var rejection string
	if err != nil {
		rejection = err.Error() // gas estimation reports a mismatch as an error
	} else if resp.Code != 0 {
		rejection = resp.RawLog
	}
	if expected, _, ok := nutil.ParseAccountSequenceMismatch(rejection); ok {
		s.sequence = expected
		resp, err = broadcast(s.number, s.sequence)
	}
	if err != nil {
		// The node may have accepted it, so read the sequence again next time.
		s.known = false
		return nil, err
	}
	if resp.Code == 0 {
		s.sequence++
	}
	return resp, nil
}
