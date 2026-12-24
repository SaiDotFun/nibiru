package localnet

import (
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestSignerSequence(t *testing.T) {
	const account = uint64(7)
	committed := uint64(3) // what a query returns
	expected := uint64(3)  // what CheckTx accepts, counting pending transactions
	var reads, broadcasts int
	read := func() (uint64, uint64, error) { reads++; return account, committed, nil }
	broadcast := func(number, sequence uint64) (*sdk.TxResponse, error) {
		broadcasts++
		if number != account {
			return nil, fmt.Errorf("account number %d", number)
		}
		if sequence != expected {
			return &sdk.TxResponse{Code: 32, RawLog: fmt.Sprintf("account sequence mismatch, expected %d, got %d: incorrect account sequence", expected, sequence)}, nil
		}
		expected++
		return &sdk.TxResponse{TxHash: fmt.Sprint(sequence)}, nil
	}
	s := new(signer)
	send := func(wantHash string, wantBroadcasts int) {
		t.Helper()
		broadcasts = 0
		resp, err := s.send(read, broadcast)
		require.NoError(t, err)
		require.Equal(t, wantHash, resp.TxHash)
		require.Equal(t, wantBroadcasts, broadcasts)
	}

	// Pending transactions advance the sequence without another read.
	send("3", 1)
	send("4", 1)
	require.Equal(t, 1, reads)

	// Another transaction from the account, such as an EVM one, takes 5.
	expected = 6
	send("6", 2)
	send("7", 1)
	require.Equal(t, 1, reads)

	// A rejection for another reason is returned as is and uses no sequence.
	resp, err := s.send(read, func(uint64, uint64) (*sdk.TxResponse, error) {
		return &sdk.TxResponse{Code: 13, RawLog: "insufficient fee"}, nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 13, resp.Code)
	send("8", 1)

	// A second mismatch is reported, not retried again.
	attempts := 0
	resp, err = s.send(read, func(_, sequence uint64) (*sdk.TxResponse, error) {
		attempts++
		return &sdk.TxResponse{Code: 32, RawLog: fmt.Sprintf("account sequence mismatch, expected %d, got %d", sequence+1, sequence)}, nil
	})
	require.NoError(t, err)
	require.EqualValues(t, 32, resp.Code)
	require.Equal(t, 2, attempts)

	// Gas estimation reports the mismatch as an error. It is signed again once.
	expected = 20
	attempts = 0
	estimate := func(number, sequence uint64) (*sdk.TxResponse, error) {
		attempts++
		resp, err := broadcast(number, sequence)
		if err == nil && resp.Code != 0 {
			return nil, errors.New(resp.RawLog)
		}
		return resp, err
	}
	resp, err = s.send(read, estimate)
	require.NoError(t, err)
	require.Equal(t, "20", resp.TxHash)
	require.Equal(t, 2, attempts)
	require.Equal(t, 1, reads)

	// After a lost response the outcome is unknown, so the chain decides.
	lost := errors.New("connection reset")
	_, err = s.send(read, func(uint64, uint64) (*sdk.TxResponse, error) { return nil, lost })
	require.ErrorIs(t, err, lost)
	committed = expected
	send(fmt.Sprint(expected), 1)
	require.Equal(t, 2, reads)
}

func TestSignerConcurrentSends(t *testing.T) {
	s := new(signer)
	var got []uint64
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = s.send(func() (uint64, uint64, error) { return 1, 0, nil },
				func(_, sequence uint64) (*sdk.TxResponse, error) {
					got = append(got, sequence) // s.mu guards got
					return &sdk.TxResponse{TxHash: "x"}, nil
				})
		}()
	}
	wg.Wait()
	require.Len(t, got, 20)
	for i, sequence := range got {
		require.EqualValues(t, i, sequence)
	}
}

func TestValidatorCannotBroadcastUnlocked(t *testing.T) {
	_, err := (CLI{}).Broadcast(nil, nil)
	require.ErrorContains(t, err, "ExecTxCmd")
	_, err = (CLI{}).NewAccounts(0, nil)
	require.ErrorContains(t, err, "positive")
}
