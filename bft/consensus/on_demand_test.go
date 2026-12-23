package consensus

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

// Callers repeat a request until its block is committed, so one can still be
// queued afterwards. It must not produce the next block too.
func TestRequestBlockIgnoresCommittedHeight(t *testing.T) {
	config := ResetConfig("consensus_on_demand_test")
	defer os.RemoveAll(config.RootDir)
	config.Consensus.OnDemandBlocks = true
	state, privVals := randGenesisState(1, false, 10, nil)
	app := kvstore.NewInMemoryApplication()
	resp, err := app.Info(context.Background(), proxy.RequestInfo)
	require.NoError(t, err)
	state.AppHash = resp.LastBlockAppHash
	cs := newStateWithConfig(config, state, privVals[0], app)
	newBlockCh := subscribe(cs.eventBus, types.EventQueryNewBlock)
	startTestRound(cs, cs.Height, cs.Round)

	ensureNewEventOnChannel(newBlockCh) // the first block needs no request
	ensureNoNewEventOnChannel(newBlockCh)

	cs.RequestBlock(2)
	ensureNewEventOnChannel(newBlockCh)
	cs.RequestBlock(2)
	ensureNoNewEventOnChannel(newBlockCh)

	// The ignored request does not block a later one.
	cs.RequestBlock(3)
	ensureNewEventOnChannel(newBlockCh)
	ensureNoNewEventOnChannel(newBlockCh)
	require.EqualValues(t, 3, cs.GetLastHeight())
}
