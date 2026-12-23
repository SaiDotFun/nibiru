package node

import (
	"errors"
	"fmt"
	"os"
	"testing"
	"time"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/internal/test"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/core"
	rpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/state/eventsearch"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
	dbm "github.com/cometbft/cometbft-db"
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

// The index can be turned off and on again on the same data.
func TestEventSearchIndexSwitch(t *testing.T) {
	config := test.ResetTestRoot("event_search_index_switch")
	t.Cleanup(func() { require.NoError(t, os.RemoveAll(config.RootDir)) })
	config.RPC.ListenAddress = ""
	config.RPC.GRPCListenAddress = ""
	config.P2P.ListenAddress = "tcp://127.0.0.1:0"
	config.P2P.PexReactor = false
	require.True(t, config.TxIndex.EventSearchIndex)
	rpcCtx := &rpctypes.Context{}
	all := &eventsearch.Filter{}

	// In-memory databases keep their data when a stopped node closes them.
	databases := map[string]dbm.DB{}
	opened := map[string]bool{}
	provider := func(ctx *cfg.DBContext) (dbm.DB, error) {
		opened[ctx.ID] = true
		if databases[ctx.ID] == nil {
			databases[ctx.ID] = dbm.NewMemDB()
		}
		return databases[ctx.ID], nil
	}
	nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
	require.NoError(t, err)

	// run starts the node, commits a transaction and returns its height.
	run := func(enabled bool, check func(*core.Environment, int64)) int64 {
		config.TxIndex.EventSearchIndex = enabled
		clear(opened)
		node, err := NewNode(config,
			privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile()), nodeKey,
			proxy.DefaultClientCreator(config.ProxyApp, config.ABCI, config.DBDir()),
			DefaultGenesisDocProviderFunc(config), provider,
			DefaultMetricsProvider(config.Instrumentation), log.NewNopLogger())
		require.NoError(t, err)
		require.NoError(t, node.Start())
		require.Equal(t, enabled, opened["event_search_v1"])
		defer func() {
			require.NoError(t, node.Stop())
			node.Wait()
		}()
		env, err := node.ConfigureRPC()
		require.NoError(t, err)
		result, err := env.BroadcastTxCommit(rpcCtx, types.Tx(fmt.Sprintf("switch-%d=x", env.BlockStore.Height())))
		require.NoError(t, err)
		require.Zero(t, result.TxResult.Code)
		check(env, result.Height)
		return result.Height
	}
	covers := func(env *core.Environment, height int64) func() bool {
		return func() bool {
			page, err := env.EventSearch(rpcCtx, all, "", 1)
			if err != nil || len(page.Coverage) == 0 {
				return false
			}
			return page.Coverage[len(page.Coverage)-1].MaxHeight >= height
		}
	}

	run(true, func(env *core.Environment, height int64) {
		require.Eventually(t, covers(env, height), 10*time.Second, 50*time.Millisecond)
	})

	off := run(false, func(env *core.Environment, height int64) {
		_, err := env.EventSearch(rpcCtx, all, "", 1)
		require.EqualError(t, err, "event search indexing is disabled")
		results, err := env.BlockResults(rpcCtx, &height)
		require.NoError(t, err)
		require.Len(t, results.TxsResults, 1)
		require.EventuallyWithT(t, func(c *assert.CollectT) {
			found, err := env.TxSearch(rpcCtx, fmt.Sprintf("tx.height = %d", height), false, nil, nil, "")
			assert.NoError(c, err)
			if found != nil {
				assert.Equal(c, 1, found.TotalCount)
			}
		}, 10*time.Second, 50*time.Millisecond)
	})

	// The old index is untouched and does not claim the heights in between.
	ranges, err := eventsearch.New(databases["event_search_v1"]).Coverage()
	require.NoError(t, err)
	require.Len(t, ranges, 1)
	require.Less(t, ranges[0].MaxHeight, off)

	// Turned on again, the index fills them from the stored block results.
	run(true, func(env *core.Environment, height int64) {
		require.Eventually(t, covers(env, height), 10*time.Second, 50*time.Millisecond)
		page, err := env.EventSearch(rpcCtx, &eventsearch.Filter{MinHeight: off, MaxHeight: off, Type: "app"}, "", 1)
		require.NoError(t, err)
		require.Equal(t, []eventsearch.HeightRange{{MinHeight: off, MaxHeight: off}}, page.Coverage)
		require.NotEmpty(t, page.Events)
	})
}

// Heights whose block results are gone when the index is turned on again stay a
// hole in the coverage.
func TestEventSearchCatchUpKeepsHoles(t *testing.T) {
	index := eventsearch.New(dbm.NewMemDB())
	t.Cleanup(func() { require.NoError(t, index.Close()) })
	for h := int64(1); h <= 3; h++ {
		require.NoError(t, index.IndexBlock(h, nil, &abci.ResponseFinalizeBlock{}))
	}
	source := &eventSearchTestSource{base: 6, committed: 8}
	source.load = func(h int64) (*abci.ResponseFinalizeBlock, error) {
		if h < 6 {
			return nil, sm.ErrNoABCIResponsesForHeight{Height: h}
		}
		return &abci.ResponseFinalizeBlock{}, nil
	}
	next := int64(1)
	require.NoError(t, catchUpEventSearch(t.Context(), source, source, index, &next, log.NewNopLogger()))
	page, err := index.Search(t.Context(), eventsearch.Filter{}, "", 1)
	require.NoError(t, err)
	require.Equal(t, []eventsearch.HeightRange{{MinHeight: 1, MaxHeight: 3}, {MinHeight: 6, MaxHeight: 8}}, page.Coverage)
}
