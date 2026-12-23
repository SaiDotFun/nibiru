//go:build pebbledb

package flatshadow

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// newStoppedNode is a closed node at the last IAVL block, with a copy that has
// followed it there. It also returns that block's commit.
func newStoppedNode(t *testing.T) (*node, types.CommitID) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	require.NoError(t, AttachGate(n.app, switchAt, func() {}))
	n.blocks(switchAt - 1 - 2)
	n.stopCaughtUp(s)
	last := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	return n, last
}

// requireStore checks which store a start chooses.
func (n *node) requireStore(height int64, flat bool) {
	n.t.Helper()
	got, err := choose(n.dir, height)
	require.NoError(n.t, err)
	require.Equal(n.t, flat, got, "switch height %d", height)
}

// openFlat starts the app on the flat store. stop closes it cleanly.
func (n *node) openFlat() (stop func()) {
	db, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.NoError(n.t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(n.t, err)
	n.app = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
	closeStore, err := CloseStore(n.app)
	require.NoError(n.t, err)
	return func() {
		require.NoError(n.t, closeStore())
		require.NoError(n.t, db.Close())
	}
}

// Clean restarts after the switch change nothing: the node has the app hashes
// and the state of one that kept running.
func TestRestartAfterTheSwitch(t *testing.T) {
	n, last := newStoppedNode(t)
	onIAVL := n.copyTo(t)
	onIAVL.reopen()
	onIAVL.blocks(1)
	firstBlock := onIAVL.state()
	require.NoError(t, onIAVL.db.Close())
	n.requireStore(switchAt, true)

	steady := n.copyTo(t)
	stop := steady.openFlat()
	steady.blocks(1)
	// Later blocks differ from IAVL, because staking stores the header with its
	// app hash.
	require.Equal(t, firstBlock, steady.state())
	want := []types.CommitID{steady.app.LastCommitID()}
	for range 5 {
		steady.blocks(1)
		want = append(want, steady.app.LastCommitID())
	}
	state := steady.state()
	stop()

	var got []types.CommitID
	for _, height := range []int64{switchAt, 0, switchAt} { // the setting may be dropped
		n.requireStore(height, true)
		stop := n.openFlat()
		require.Equal(t, last, n.app.LastCommitID())
		for range 2 {
			n.blocks(1)
			last = n.app.LastCommitID()
			got = append(got, last)
		}
		stop()
	}
	require.Equal(t, want, got)
	stop = n.openFlat()
	require.Equal(t, state, n.state())
	stop()
}

// A rollback on the flat store gives the state and app hash that the node had at
// that height, and the same blocks then give the same app hashes again. The last
// IAVL height is the lowest one, and reports the IAVL app hash.
func TestRollbackAfterTheSwitch(t *testing.T) {
	switched, last := newStoppedNode(t)
	switched.requireStore(switchAt, true)
	const tip = switchAt + 4
	for _, target := range []int64{switchAt + 1, switchAt - 1} {
		t.Run(fmt.Sprintf("to %d", target), func(t *testing.T) {
			n := switched.copyTo(t)
			stop := n.openFlat()
			require.Equal(t, last, n.app.LastCommitID())
			commits := map[int64]types.CommitID{n.height: last}
			states := map[int64][]string{n.height: n.state()}
			at := map[int64]node{n.height: *n}
			for n.height < tip {
				n.blocks(1)
				commits[n.height] = n.app.LastCommitID()
				states[n.height] = n.state()
				at[n.height] = *n
			}
			// The rollback command does this and exits.
			require.NoError(t, n.app.CommitMultiStore().RollbackToVersion(target))
			stop()

			n.requireStore(switchAt, true)
			stop = n.openFlat()
			require.Equal(t, commits[target], n.app.LastCommitID())
			info := n.app.Info(abci.RequestInfo{}) // what consensus asks
			require.Equal(t, target, info.LastBlockHeight)
			require.Equal(t, commits[target].Hash, info.LastBlockAppHash)
			require.Equal(t, states[target], n.state())
			n.height, n.time, n.parent = at[target].height, at[target].time, at[target].parent
			for n.height < tip {
				n.blocks(1)
				require.Equal(t, commits[n.height], n.app.LastCommitID())
			}
			require.Equal(t, states[tip], n.state())
			stop()
		})
	}
}

// A node that stopped at the last IAVL block can restart there any number of
// times. It switches only when the setting asks for it.
func TestRestartBeforeTheSwitch(t *testing.T) {
	n, last := newStoppedNode(t)
	imported := n.importedAt()
	for range 2 {
		n.requireStore(0, false)
		n.reopen()
		require.Equal(t, last, n.app.LastCommitID())
		s := n.start()
		n.stopCaughtUp(s)
		require.NoError(t, n.db.Close())
	}
	require.Equal(t, imported, n.importedAt(), "the copy goes on without a new import")

	without := n.copyTo(t)
	without.requireStore(0, false)
	without.reopen()
	without.blocks(1)
	want := without.state()
	require.NoError(t, without.db.Close())

	n.requireStore(switchAt, true)
	n.requireStore(switchAt, true)
	require.Equal(t, want, n.runFlat())
}
