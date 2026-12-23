//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// missWrite writes to IAVL without the listeners, as a fault in the capture would
// look: the write is in the app hash, but not in the journal.
func (n *node) missWrite() {
	for _, key := range n.app.GetStoreKeys() {
		if key.Name() == "upgrade" {
			n.app.CommitMultiStore().GetCommitKVStore(key).(types.KVStore).Set([]byte{0xEE, 1}, []byte("missed"))
			return
		}
	}
	n.t.Fatal("no upgrade store")
}

// requireRefusal checks that the mark refuses the switch and nothing else.
func (n *node) requireRefusal() {
	n.t.Helper()
	for _, height := range []int64{0, n.height + 5} {
		flat, err := choose(n.dir, height)
		require.NoError(n.t, err, "below the switch the node runs on IAVL")
		require.False(n.t, flat)
	}
	flat, err := choose(n.dir, n.height+1)
	require.ErrorContains(n.t, err, `store "upgrade"`)
	require.ErrorContains(n.t, err, filepath.Join(n.dir, differsFile))
	require.False(n.t, flat)
}

func TestCompareWhileFollowing(t *testing.T) {
	reached, release := make(chan struct{}), make(chan struct{})
	var once sync.Once
	atStep = func(step string) {
		if step == "comparing" {
			once.Do(func() { close(reached) })
			<-release
		}
	}
	defer func() { atStep = func(string) {} }()
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	<-reached
	n.missWrite()
	n.blocks(2)
	close(release)
	<-s.guard.failed
	require.ErrorContains(t, s.guard.Err(), `store "upgrade"`)
	n.blocks(1) // the node goes on
	require.NoError(t, s.Stop())
	require.NoError(t, n.db.Close())
	require.NoDirExists(t, s.path(compareName))
	n.requireRefusal()

	// A new import has the record, but the cause may still be there.
	n.reopen()
	s = n.start()
	n.blocks(1)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	n.requireRefusal()
	require.NoError(t, os.Remove(filepath.Join(n.dir, differsFile)))
	n.requireSwitch()
}

// waitFor waits for the copy without comparing it with IAVL.
func (n *node) waitFor(s *Shadow) {
	n.t.Helper()
	for end := time.Now().Add(time.Minute); s.Height() != n.height; time.Sleep(time.Millisecond) {
		require.NoError(n.t, s.guard.Err())
		require.True(n.t, time.Now().Before(end), "the copy does not follow")
	}
}

func TestCompareAtTheSwitch(t *testing.T) {
	for _, miss := range []bool{false, true} {
		n := newNode(t)
		n.blocks(2)
		s, err := Start(n.app, n.db, n.dir, false, log.NewNopLogger())
		require.NoError(t, err)
		n.blocks(1)
		n.waitFor(s)
		if miss {
			n.missWrite()
		}
		n.blocks(2)
		n.waitFor(s)
		require.NoError(t, s.Stop())
		require.NoError(t, n.db.Close())
		flat, err := chooseWith(n.dir, n.height+1, true)
		if !miss {
			require.NoError(t, err)
			require.True(t, flat)
			continue
		}
		require.ErrorContains(t, err, `store "upgrade"`)
		require.False(t, flat)
		n.requireRefusal()
	}
}
