package localnet

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// ExecTxBatch sends fixed-gas validator commands in order before waiting for
// delivery. Pass positional arguments only. Use ExecTxCmd for simulation or
// when an argument depends on a previous result. A failed batch is not atomic:
// results cover the accepted prefix, with nil entries for missing receipts.
func (c CLI) ExecTxBatch(newCmd func() *cobra.Command, commands ...[]string) (results []*sdk.TxResponse, err error) {
	if len(commands) == 0 {
		return nil, nil
	}
	if c.TxGas == flags.GasFlagAuto {
		return nil, errors.New("batch requires fixed gas")
	}
	for i, args := range commands {
		for _, arg := range args {
			if strings.HasPrefix(arg, "-") {
				return nil, fmt.Errorf("batch command %d requires positional arguments only", i)
			}
		}
	}
	lock, err := c.LockValidator()
	if err != nil {
		return nil, err
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, unlockErr)
		}
	}()
	account, seq, err := c.ClientCtx.AccountRetriever.GetAccountNumberSequence(c.ClientCtx, c.FromAddr)
	if err != nil {
		return nil, fmt.Errorf("query batch signer: %w", err)
	}
	return sendBatch(seq, len(commands), func(i int, sequence uint64) (*sdk.TxResponse, error) {
		cmd := newCmd()
		args := setTxRetryFlags(c.txArgs(commands[i]), strconv.FormatUint(account, 10), strconv.FormatUint(sequence, 10))
		return c.broadcastTx(cmd, args, renderNibidCmd("tx", cmd, args))
	}, c.WaitForTx)
}

func sendBatch(start uint64, count int, send func(int, uint64) (*sdk.TxResponse, error), wait func(string) (*sdk.TxResponse, error)) ([]*sdk.TxResponse, error) {
	if count > 0 && uint64(count-1) > math.MaxUint64-start {
		return nil, errors.New("batch sequence overflow")
	}
	hashes := make([]string, 0, count)
	var failure error
	for i := 0; i < count; i++ {
		seq := start + uint64(i)
		tx, err := send(i, seq)
		if err != nil {
			failure = fmt.Errorf("batch command %d sequence %d: %w", i, seq, err)
			break
		}
		if tx.Code != 0 || tx.TxHash == "" {
			failure = fmt.Errorf("batch command %d sequence %d: CheckTx code %d, hash %q: %s", i, seq, tx.Code, tx.TxHash, tx.RawLog)
			break
		}
		hashes = append(hashes, tx.TxHash)
	}
	// Even after a rejection, earlier broadcasts may still consume sequences.
	results := make([]*sdk.TxResponse, len(hashes))
	for i, hash := range hashes {
		tx, err := wait(hash)
		results[i] = tx
		if err != nil {
			failure = errors.Join(failure, fmt.Errorf("batch command %d hash %s: %w", i, hash, err))
		} else if tx.Code != 0 {
			failure = errors.Join(failure, fmt.Errorf("batch command %d hash %s delivered code %d: %s", i, hash, tx.Code, tx.RawLog))
		}
	}
	return results, failure
}
