//go:build pebbledb

package history_test

import (
	"context"
	"fmt"
	"math/rand"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

var switchKeys = map[string]*types.KVStoreKey{
	"acc":  types.NewKVStoreKey("acc"),
	"bank": types.NewKVStoreKey("bank"),
	"evm":  types.NewKVStoreKey("evm"),
}

func switchTime(height int64) time.Time { return time.Unix(1_700_000_000+height, 0).UTC() }

// node is a BaseApp whose blocks write the same records on any store.
type node struct {
	t      *testing.T
	app    *baseapp.BaseApp
	server abci.Application
}

func openNode(t *testing.T, store types.CommitMultiStore) *node {
	t.Helper()
	app := baseapp.NewBaseApp("switch", log.NewNopLogger(), dbm.NewMemDB(), nil,
		func(app *baseapp.BaseApp) { app.SetCMS(store) })
	app.MountKVStores(switchKeys)
	app.SetInitChainer(func(sdk.Context, abci.RequestInitChain) abci.ResponseInitChain {
		return abci.ResponseInitChain{}
	})
	app.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		rng := rand.New(rand.NewSource(ctx.BlockHeight()))
		for _, name := range []string{"acc", "bank", "evm"} {
			kv := ctx.KVStore(switchKeys[name])
			for range rng.Intn(8) {
				key := []byte{"\x00\x01a\xff"[rng.Intn(4)], "\x00\x01b\xff"[rng.Intn(4)]}
				if rng.Intn(3) == 0 {
					kv.Delete(key)
				} else {
					kv.Set(key, make([]byte, rng.Intn(4)))
				}
			}
		}
		return sdk.ResponseBeginBlock{}
	})
	require.NoError(t, app.LoadLatestVersion())
	return &node{t: t, app: app, server: app.ABCIServer()}
}

func (n *node) runTo(height int64) {
	n.t.Helper()
	ctx := context.Background()
	for h := n.app.LastBlockHeight() + 1; h <= height; h++ {
		if h == 1 {
			_, err := n.server.InitChain(ctx, &abci.RequestInitChain{InitialHeight: 1, Time: switchTime(0)})
			require.NoError(n.t, err)
		}
		_, err := n.server.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: h, Time: switchTime(h)})
		require.NoError(n.t, err)
		_, err = n.server.Commit(ctx, &abci.RequestCommit{})
		require.NoError(n.t, err)
	}
}

func (n *node) blockTime(height int64) time.Time {
	n.t.Helper()
	ctx, err := n.app.CreateQueryContext(height, false)
	require.NoError(n.t, err, "height %d", height)
	return ctx.BlockTime().UTC()
}

// records lists every store at height in both directions.
func (n *node) records(height int64) []string {
	n.t.Helper()
	ctx, err := n.app.CreateQueryContext(height, false)
	require.NoError(n.t, err, "height %d", height)
	var out []string
	for _, name := range []string{"acc", "bank", "evm"} {
		kv := ctx.KVStore(switchKeys[name])
		for _, it := range []types.Iterator{kv.Iterator(nil, nil), kv.ReverseIterator(nil, nil)} {
			for ; it.Valid(); it.Next() {
				require.Equal(n.t, it.Value(), kv.Get(it.Key()))
				out = append(out, fmt.Sprintf("%s/%x=%x", name, it.Key(), it.Value()))
			}
			require.NoError(n.t, it.Close())
		}
	}
	return out
}

// query reads one key by ABCI path. The IAVL store ignores the height of a
// /subspace query, so that path cannot be compared.
func (n *node) query(key string, height int64) *abci.ResponseQuery {
	n.t.Helper()
	res, err := n.server.Query(context.Background(), &abci.RequestQuery{
		Path: "/store/bank/key", Data: []byte(key), Height: height,
	})
	require.NoError(n.t, err)
	return res
}

// TestHistoryAfterSwitch moves a chain from IAVL to the flat store at one
// height and compares every historical read with the same chain left on IAVL.
func TestHistoryAfterSwitch(t *testing.T) {
	const switched, tip = 30, 45
	source, err := dbm.NewPebbleDBWithOpts("iavl", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })
	iavl := openNode(t, rootmulti.NewStore(source, log.NewNopLogger()))
	iavl.runTo(switched)

	target, err := dbm.NewPebbleDBWithOpts("flat", "", &pebble.Options{FS: vfs.NewMem()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = target.Close() })
	_, err = live.Import(context.Background(), source, target, live.Options{Height: switched})
	require.NoError(t, err)
	_, err = multi.Adopt(target.DB(), switched, switchTime(switched))
	require.NoError(t, err)

	open := func() (*node, *multi.Store) {
		store := multi.NewStore(target.DB(), log.NewNopLogger())
		return openNode(t, store), store
	}
	requireServed := func(n *node, oldest, latest int64) {
		t.Helper()
		for h := oldest; h <= latest; h++ {
			require.Equal(t, iavl.records(h), n.records(h), "height %d", h)
			if h < latest {
				require.Equal(t, switchTime(h), n.blockTime(h))
			}
			for _, key := range []string{"a\x00", "ab", "a\xff"} {
				want, got := iavl.query(key, h), n.query(key, h)
				require.Zero(t, got.Code, got.Log)
				require.Equal(t, want.Value, got.Value, "%x at height %d", key, h)
			}
		}
		for _, h := range []int64{1, oldest - 1} {
			if h >= oldest || h < 1 {
				continue
			}
			message := fmt.Sprintf(
				"height is outside retained history: height %d, oldest %d", h, oldest)
			_, err := n.app.CreateQueryContext(h, false)
			require.ErrorContains(t, err, message)
			res := n.query("ab", h)
			require.NotZero(t, res.Code)
			require.Contains(t, res.Log, message)
			require.Empty(t, res.Value)
		}
		_, err := n.app.CreateQueryContext(latest+1, false)
		require.Error(t, err)
	}

	// Before the first flat block, the node answers like IAVL after a restart.
	// Neither knows the time of the latest block until the next one.
	flat, store := open()
	iavl = openNode(t, rootmulti.NewStore(source, log.NewNopLogger()))
	requireServed(flat, switched, switched)
	require.Equal(t, iavl.blockTime(switched), flat.blockTime(switched))

	iavl.runTo(tip)
	flat.runTo(tip - 5)
	require.Equal(t, switchTime(tip-5), flat.blockTime(tip-5))
	requireServed(flat, switched, tip-5)

	require.NoError(t, store.Close())
	flat, store = open()
	requireServed(flat, switched, tip-5)

	// Backfill runs beside new blocks and opens the older heights.
	done := make(chan error, 1)
	go func() {
		done <- backfill.Run(context.Background(), backfill.Config{Source: source, Dest: target.DB()})
	}()
	flat.runTo(tip)
	require.NoError(t, <-done)
	requireServed(flat, 1, tip)
	require.NoError(t, store.Close())
}
