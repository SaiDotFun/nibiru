//go:build pebbledb

package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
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

// holdAt stops the copy's goroutine when it first comes to step.
func holdAt(t *testing.T, step string) (reached <-chan struct{}, release func()) {
	came, goOn := make(chan struct{}), make(chan struct{})
	var once sync.Once
	atStep = func(at string) {
		if at == step {
			once.Do(func() { close(came) })
			<-goOn
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	return came, sync.OnceFunc(func() { close(goOn) })
}

func TestCompareWhileFollowing(t *testing.T) {
	for _, tc := range []struct{ name, step, reason string }{
		// The blocks are compared from a height that has the fault already.
		{"by the whole state", "comparing blocks", ""},
		// The whole state was equal before the fault.
		{"by its block", "compared", "the changes of this block differ"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reached, release := holdAt(t, tc.step)
			defer release()
			n := newNode(t)
			n.blocks(2)
			s := n.start()
			n.blocks(1)
			<-reached
			n.missWrite()
			n.blocks(2)
			n.waitFor(s)
			release()
			<-s.guard.failed
			require.ErrorContains(t, s.guard.Err(), `store "upgrade"`)
			if tc.reason != "" {
				require.ErrorContains(t, s.guard.Err(), tc.reason)
			} else {
				require.NotContains(t, s.guard.Err().Error(), "of this block")
			}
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
		})
	}
}

// A finished comparison counts after a restart, and the switch needs no other.
func TestCompareOnce(t *testing.T) {
	compared := make(chan struct{}, 10)
	var whole atomic.Int64
	atStep = func(step string) {
		switch step {
		case "comparing":
			whole.Add(1)
		case "compared":
			compared <- struct{}{}
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(2)
	<-compared
	n.stopCaughtUp(s)
	for range 2 {
		n.restart()
		s = n.start()
		n.blocks(2)
		n.stopCaughtUp(s)
	}
	require.NoError(t, n.db.Close())
	n.requireSwitch()
	require.EqualValues(t, 1, whole.Load())
}

// waitFor waits for the copy without comparing it with IAVL.
func (n *node) waitFor(s *Shadow) {
	n.t.Helper()
	for end := time.Now().Add(time.Minute); s.Height() != n.height; time.Sleep(time.Millisecond) {
		require.NoError(n.t, s.guard.Err())
		require.True(n.t, time.Now().Before(end), "the copy does not follow")
	}
}

// A copy that was not compared while it followed is compared at the switch.
func TestCompareAtTheSwitch(t *testing.T) {
	for _, tc := range []struct{ miss, flag bool }{{false, false}, {false, true}, {true, false}, {true, true}} {
		t.Run(fmt.Sprintf("missed write %v, flag %v", tc.miss, tc.flag), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			s, err := Start(n.app, n.db, n.dir, 0, log.NewNopLogger())
			require.NoError(t, err)
			n.blocks(1)
			n.waitFor(s)
			if tc.miss {
				n.missWrite()
			}
			n.blocks(2)
			n.waitFor(s)
			require.NoError(t, s.Stop())
			require.NoError(t, n.db.Close())
			flat, err := chooseWith(n.dir, n.height+1, tc.flag)
			if !tc.miss {
				require.NoError(t, err)
				require.True(t, flat)
				return
			}
			require.ErrorContains(t, err, `store "upgrade"`)
			require.False(t, flat)
			n.requireRefusal()
		})
	}
}

// A comparison at the stop counts only when it has finished.
func TestStopDuringTheComparisonAtTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s, err := Start(n.app, n.db, n.dir, 0, log.NewNopLogger())
	require.NoError(t, err)
	n.blocks(1)
	n.waitFor(s)
	n.blocks(2)
	n.waitFor(s)
	require.NoError(t, s.Stop())
	require.NoError(t, n.db.Close())

	ctx, stop := context.WithCancel(context.Background())
	compared := 0
	atStep = func(step string) {
		if step == "comparing" {
			compared++
			stop()
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	flat, err := ChooseStore(ctx, n.dir, n.height+1, false, func() (dbm.DB, error) {
		return dbm.NewDB("application", dbm.PebbleDBBackend, n.dir)
	}, log.NewNopLogger())
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, flat)
	n.requireSwitch()
	require.Equal(t, 2, compared, "the next start compares the whole state")
}

// The operator follows the text of the refusal.
func TestFreshCopyAfterADifference(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s, err := Start(n.app, n.db, n.dir, 0, log.NewNopLogger())
	require.NoError(t, err)
	n.blocks(1)
	n.waitFor(s)
	n.missWrite()
	n.blocks(2)
	n.waitFor(s)
	require.NoError(t, s.Stop())
	require.NoError(t, n.db.Close())
	_, err = choose(n.dir, n.height+1)
	require.ErrorContains(t, err, `store "upgrade"`)
	_, err = choose(n.dir, n.height+1)
	require.ErrorContains(t, err, "it makes a fresh copy")
	require.ErrorContains(t, err, s.path(flatName))

	// Without a fresh copy the difference is found again.
	mark := filepath.Join(n.dir, differsFile)
	require.NoError(t, os.Remove(mark))
	_, err = choose(n.dir, n.height+1)
	require.ErrorContains(t, err, `store "upgrade"`)

	require.NoError(t, os.Remove(mark))
	require.NoError(t, os.RemoveAll(s.path(flatName)))
	n.requireSwitch()
}

// The node says at the switch height what the next start still has to do. After a
// complete comparison that is nothing, and the next start switches.
func TestSwitchAfterACompleteComparison(t *testing.T) {
	reached, release := holdAt(t, "comparing")
	defer release()
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(3)
	<-reached
	n.waitFor(s)
	require.Contains(t, s.Note(), "finishes the comparison first")
	release()
	require.Eventually(t, func() bool { return s.Note() == "" }, time.Minute, time.Millisecond)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	atStep = func(step string) { require.NotEqual(t, "comparing", step) }
	n.requireSwitch()
}

// Only the import that the same start has made needs no comparison.
func TestCompareAnEarlierImportOfTheLastBlock(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s, err := Start(n.app, n.db, n.dir, 0, log.NewNopLogger())
	require.NoError(t, err)
	n.blocks(1)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	require.Equal(t, n.height, n.importedAt())
	for _, tc := range []struct {
		rebuilt bool
		want    int
	}{{false, 1}, {true, 0}} {
		t.Run(fmt.Sprintf("rebuilt %v", tc.rebuilt), func(t *testing.T) {
			n := n.in(t.TempDir())
			n.t = t
			require.NoError(t, os.CopyFS(n.dir, os.DirFS(s.dataDir)))
			if tc.rebuilt {
				require.NoError(t, os.RemoveAll(filepath.Join(n.dir, "flat.db")))
			}
			compared := 0
			atStep = func(step string) {
				if step == "comparing" {
					compared++
				}
			}
			defer func() { atStep = func(string) {} }()
			n.requireSwitch()
			require.Equal(t, tc.want, compared)
		})
	}
}

// A recorded difference is reported from the first start on and refuses every
// way to the flat store.
func TestRecordedDifferenceIsReported(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	require.NoError(t, (&Shadow{dataDir: n.dir}).markDiffers(&live.Difference{Height: 2}))
	s := n.start()
	require.Contains(t, s.Note(), "will refuse the switch")
	n.blocks(1)
	n.stopCaughtUp(s)
	require.Contains(t, s.Note(), "will refuse the switch")
	require.NoError(t, n.db.Close())

	_, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, differsFile)
	flat, err := choose(n.dir, n.height+1)
	require.ErrorContains(t, err, differsFile)
	require.False(t, flat)
	require.NoError(t, os.Remove(filepath.Join(n.dir, differsFile)))
	n.requireSwitch()
}

func TestOnlyDamageLeadsToANewImport(t *testing.T) {
	require.ErrorIs(t, importAfter(pebble.ErrCorruption), flatswitch.ErrNotReady)
	difference := errors.Join(&live.Difference{Height: 2}, pebble.ErrCorruption)
	require.NotErrorIs(t, importAfter(difference), flatswitch.ErrNotReady)
	require.NoError(t, importAfter(nil))
}
