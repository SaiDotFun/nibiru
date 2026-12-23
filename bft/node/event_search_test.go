package node

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type eventSearchTestSource struct {
	base      int64
	committed int64
	load      func(int64) (*abci.ResponseFinalizeBlock, error)
	badBody   int64
}

func (s *eventSearchTestSource) Base() int64 { return s.base }
func (s *eventSearchTestSource) ReadBlock(height int64) (*types.Block, error) {
	if height == s.badBody {
		return nil, store.ErrCorruptBlock
	}
	return nil, nil
}
func (s *eventSearchTestSource) Load() (sm.State, error) {
	return sm.State{LastBlockHeight: s.committed}, nil
}
func (s *eventSearchTestSource) LoadFinalizeBlockResponse(h int64) (*abci.ResponseFinalizeBlock, error) {
	return s.load(h)
}

func TestEventSearchCatchUp(t *testing.T) {
	index := eventsearch.New(dbm.NewMemDB())
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	empty := &abci.ResponseFinalizeBlock{}
	require.NoError(t, index.IndexBlock(10, nil, empty))
	var attempts []int64
	transient := errors.New("temporary read failure")
	source := &eventSearchTestSource{base: 10, committed: 13}
	source.load = func(h int64) (*abci.ResponseFinalizeBlock, error) {
		attempts = append(attempts, h)
		switch h {
		case 9:
			return nil, sm.ErrNoABCIResponsesForHeight{Height: h}
		case 12:
			if attempts[len(attempts)-2] != 12 {
				return nil, transient
			}
		}
		return empty, nil
	}
	next := int64(9)
	require.ErrorIs(t, catchUpEventSearch(t.Context(), source, source, index, &next, log.NewNopLogger()), transient)
	require.Equal(t, int64(12), next)
	require.NoError(t, catchUpEventSearch(t.Context(), source, source, index, &next, log.NewNopLogger()))
	require.Equal(t, []int64{9, 11, 12, 12, 13}, attempts)
	require.Equal(t, int64(14), next)
	ranges, err := index.Coverage()
	require.NoError(t, err)
	require.Equal(t, []eventsearch.HeightRange{{MinHeight: 10, MaxHeight: 13}}, ranges)
}

func TestEventSearchCatchUpSkipsCorruptHistory(t *testing.T) {
	index := eventsearch.New(dbm.NewMemDB())
	t.Cleanup(func() { require.NoError(t, index.Close()) })

	source := &eventSearchTestSource{base: 9, committed: 12, badBody: 11}
	source.load = func(h int64) (*abci.ResponseFinalizeBlock, error) {
		if h == 9 {
			return nil, sm.ErrABCIResponseCorruptedOrSpecChangeForHeight{Height: h}
		}
		return &abci.ResponseFinalizeBlock{}, nil
	}
	var next int64
	require.NoError(t, catchUpEventSearch(t.Context(), source, source, index, &next, log.NewNopLogger()))
	require.Equal(t, int64(13), next)
	ranges, err := index.Coverage()
	require.NoError(t, err)
	require.Equal(t, []eventsearch.HeightRange{{MinHeight: 10, MaxHeight: 10}, {MinHeight: 12, MaxHeight: 12}}, ranges)
}

func TestEventSearchIndexesFinalizedTransactions(t *testing.T) {
	config := test.ResetTestRoot("event_search_finalize_block")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.RPC.ListenAddress = ""
	config.RPC.GRPCListenAddress = ""
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.P2P.PexReactor = false
	config.Storage.DiscardABCIResponses = false

	node, err := DefaultNewNode(config, log.NewNopLogger())
	require.NoError(t, err)
	require.NoError(t, node.Start())
	t.Cleanup(func() { require.NoError(t, node.Stop()) })

	env, err := node.ConfigureRPC()
	require.NoError(t, err)
	tx := types.Tx("abci2-event-search=committed")
	rpcCtx := &rpctypes.Context{}
	result, err := env.BroadcastTxCommit(rpcCtx, tx)
	require.NoError(t, err)
	require.Zero(t, result.CheckTx.Code)
	require.Zero(t, result.TxResult.Code)

	filter := eventsearch.Filter{
		MinHeight: result.Height,
		MaxHeight: result.Height,
		Phases:    []string{eventsearch.PhaseTx},
		Type:      "app",
	}
	require.EventuallyWithT(t, func(c *assert.CollectT) {
		page, err := env.EventSearch(rpcCtx, &filter, "", 10)
		if !assert.NoError(c, err) || !assert.NotEmpty(c, page.Events) {
			return
		}
		assert.Equal(c, fmt.Sprintf("%X", tx.Hash()), page.Events[0].TxHash)
		assert.Equal(c, result.Height, page.Events[0].Height)
	}, 10*time.Second, 50*time.Millisecond)
}
