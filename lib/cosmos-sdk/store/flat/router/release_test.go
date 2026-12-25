//go:build pebbledb

package router_test

import (
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Retire moves new requests to flat at once, and waits for the views and
// iterators that still read IAVL.
func TestRetireWaitsForReaders(t *testing.T) {
	want := oracle(t, last)
	dir := t.TempDir()
	switchNode(t, dir, last)
	n := openSwitched(t, dir)
	require.NoError(t, backfill.Run(t.Context(), backfill.Config{Source: n.frozen, Dest: n.flatDB.DB()}))
	require.EqualValues(t, last, n.routed.Newest())
	drained := func(keep int64) bool {
		t.Helper()
		runtime.GC()
		ok, err := n.routed.Retire(keep)
		require.NoError(t, err)
		return ok
	}
	eventually := func(keep int64) {
		t.Helper()
		require.Eventually(t, func() bool { return drained(keep) }, time.Minute, time.Millisecond)
	}

	view, err := n.routed.FrozenView(8)
	require.NoError(t, err)
	it := view.GetKVStore(bankKey).Iterator(nil, nil)
	require.True(t, drained(8), "a view at the kept height does not matter")
	require.False(t, drained(5))
	require.EqualValues(t, 5, n.routed.Newest())
	for h := int64(1); h <= last; h++ {
		requireHeight(t, n.app, h, want[h])
	}
	prove := func(h int64) abci.ResponseQuery {
		return n.app.Query(abci.RequestQuery{Path: "/store/bank/key", Data: []byte{1, 1}, Height: h, Prove: true})
	}
	require.Zero(t, prove(5).Code)
	res := prove(6)
	require.NotZero(t, res.Code)
	require.Contains(t, res.Log, "IAVL has released the height")
	_, err = n.routed.FrozenView(6)
	require.ErrorIs(t, err, flat.ErrPruned)

	view = nil
	for range 5 { // the iterator alone holds the height
		require.False(t, drained(5))
	}
	for ; it.Valid(); it.Next() {
	}
	require.NoError(t, it.Close())
	runtime.KeepAlive(it)
	it = nil
	eventually(5)

	old, err := n.routed.FrozenView(3)
	require.NoError(t, err)
	require.NoError(t, n.flatDB.SetSync(flat.MetaKey("prune/cutoff"), sdk.Uint64ToBigEndian(4)))
	_, err = n.routed.FrozenView(3)
	require.ErrorIs(t, err, flat.ErrPruned)
	require.True(t, n.routed.ReadersBelow(4))
	require.False(t, n.routed.ReadersBelow(3))
	runtime.KeepAlive(old)
	old = nil
	require.Eventually(t, func() bool { runtime.GC(); return !n.routed.ReadersBelow(4) }, time.Minute, time.Millisecond)
	n.close(t)

	n = openSwitched(t, dir) // the limit survives a restart
	defer n.close(t)
	require.EqualValues(t, 5, n.routed.Newest())
	require.Zero(t, prove(5).Code)
	require.NotZero(t, prove(6).Code)
	eventually(0)
	require.NotZero(t, prove(5).Code)
	for h := int64(4); h <= last; h++ {
		requireHeight(t, n.app, h, want[h])
	}
}
