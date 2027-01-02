package privval

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
)

// Close must end a retry loop that is in progress. Node shutdown waits on the
// consensus routine, which signs synchronously.
func TestRetrySignerClientCloseStopsRetries(t *testing.T) {
	// No remote signer dials in, so every attempt fails after the accept timeout.
	endpoint := newSignerListenerEndpoint(log.TestingLogger(), "tcp://127.0.0.1:0", testTimeoutReadWrite)
	endpoint.timeoutAccept = 50 * time.Millisecond
	sc, err := NewSignerClient(endpoint, "chain-id")
	require.NoError(t, err)
	t.Cleanup(func() { _ = endpoint.Stop() })

	// Retry without a limit, with a wait longer than the test.
	rsc := NewRetrySignerClient(sc, 0, time.Minute)
	calls := map[string]func() error{
		"GetPubKey":    func() error { _, err := rsc.GetPubKey(); return err },
		"SignVote":     func() error { return rsc.SignVote("chain-id", &cmtproto.Vote{}) },
		"SignProposal": func() error { return rsc.SignProposal("chain-id", &cmtproto.Proposal{}) },
	}
	done := make(chan error, len(calls))
	for _, call := range calls {
		go func() { done <- call() }()
	}

	time.Sleep(300 * time.Millisecond)
	require.NoError(t, rsc.Close())
	for range calls {
		select {
		case err := <-done:
			require.Error(t, err)
		case <-time.After(5 * time.Second):
			t.Fatal("a retry loop kept running after Close")
		}
	}
	require.NotPanics(t, func() { _ = rsc.Close() })
}
