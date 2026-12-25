package localnet

import (
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestBatchResolvesAcceptedPrefix(t *testing.T) {
	var calls []string
	missing := errors.New("index timeout")
	results, err := sendBatch(17, 5, func(i int, seq uint64) (*sdk.TxResponse, error) {
		calls = append(calls, fmt.Sprintf("send %d", seq))
		if i == 3 {
			return &sdk.TxResponse{Code: 32, RawLog: "sequence mismatch"}, nil
		}
		return &sdk.TxResponse{TxHash: fmt.Sprint(i)}, nil
	}, func(hash string) (*sdk.TxResponse, error) {
		calls = append(calls, "wait "+hash)
		switch hash {
		case "0":
			return &sdk.TxResponse{Code: 7, RawLog: "delivery failed"}, nil
		case "1":
			return nil, missing
		default:
			return &sdk.TxResponse{TxHash: hash}, nil
		}
	})
	require.Equal(t, []string{"send 17", "send 18", "send 19", "send 20", "wait 0", "wait 1", "wait 2"}, calls)
	require.ErrorContains(t, err, "sequence mismatch")
	require.ErrorContains(t, err, "delivery failed")
	require.ErrorIs(t, err, missing)
	require.Len(t, results, 3)
	require.EqualValues(t, 7, results[0].Code)
	require.Nil(t, results[1])
	require.Equal(t, "2", results[2].TxHash)
}

func TestBatchBoundaries(t *testing.T) {
	_, err := sendBatch(math.MaxUint64, 2, nil, nil)
	require.ErrorContains(t, err, "overflow")
	_, err = (CLI{}).ExecTxBatch(nil)
	require.NoError(t, err)
	_, err = (CLI{}).ExecTxBatch(nil, []string{"send", "--sequence=4"})
	require.ErrorContains(t, err, "positional")
	_, err = (CLI{TxGas: "auto"}).ExecTxBatch(nil, []string{"send"})
	require.ErrorContains(t, err, "fixed gas")
	for _, failure := range []error{nil, errors.New("broadcast failed")} {
		attempts := 0
		results, err := sendBatch(0, 2, func(int, uint64) (*sdk.TxResponse, error) {
			attempts++
			return &sdk.TxResponse{}, failure
		}, nil)
		require.Error(t, err)
		require.Empty(t, results)
		require.Equal(t, 1, attempts)
	}
}
