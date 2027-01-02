//go:build pebbledb && nibiru_flat_staged

package flatshadow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func (n *node) requireFollowing(s *Shadow) {
	n.t.Helper()
	require.Eventually(n.t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
}

func (n *node) startUnchecked() *Shadow {
	s, err := Start(n.app, n.db, n.dir, 0, log.NewNopLogger())
	require.NoError(n.t, err)
	return s
}

// copyTo returns the closed node on a copy of its files.
func (n *node) copyTo(t *testing.T) *node {
	other := n.in(t.TempDir())
	other.t = t
	require.NoError(t, os.CopyFS(other.dir, os.DirFS(n.dir)))
	return other
}

// takeApp replaces the application.db of n by that of from. Both are closed.
func (n *node) takeApp(from *node) {
	path := filepath.Join(n.dir, "application.db")
	require.NoError(n.t, os.RemoveAll(path))
	require.NoError(n.t, os.CopyFS(path, os.DirFS(filepath.Join(from.dir, "application.db"))))
	n.height, n.time, n.parent = from.height, from.time, from.parent
}

func (n *node) reopen() {
	n.openDB()
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.EmptyAppOptions{})
}

// requireSwitch switches the closed node n at its next height and compares the
// first flat block with the same block on IAVL.
func (n *node) requireSwitch() {
	n.t.Helper()
	stayed := n.copyTo(n.t)
	stayed.reopen()
	require.Equal(n.t, n.height, stayed.app.LastBlockHeight())
	stayed.blocks(1)
	want := stayed.state()
	require.NoError(n.t, stayed.db.Close())
	flat, err := choose(n.dir, n.height+1)
	require.NoError(n.t, err)
	require.True(n.t, flat)
	require.Equal(n.t, want, n.runFlat())
}

// Lost, shortened and abandoned journals beside a copy at the source's height.
func TestReviewJournals(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.startUnchecked()
	n.blocks(1)
	n.requireFollowing(s)
	n.blocks(3)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	at6 := n.copyTo(t)
	n.reopen()
	s = n.startUnchecked()
	n.blocks(1)
	n.stopCaughtUp(s)
	require.Less(t, n.importedAt(), int64(6))
	require.NoError(t, n.db.Close())
	at7 := n

	t.Run("lost", func(t *testing.T) {
		n := at7.copyTo(t)
		require.NoError(t, os.RemoveAll(filepath.Join(n.dir, journalDir)))
		n.requireSwitch()
	})
	t.Run("short", func(t *testing.T) {
		n := at7.copyTo(t)
		path := filepath.Join(n.dir, journalDir)
		require.NoError(t, os.RemoveAll(path))
		require.NoError(t, os.CopyFS(path, os.DirFS(filepath.Join(at6.dir, journalDir))))
		n.requireSwitch()
	})
	for _, lost := range []bool{false, true} {
		t.Run(fmt.Sprintf("abandoned block, journal lost %v", lost), func(t *testing.T) {
			other := at6.copyTo(t)
			other.time = other.time.Add(time.Hour)
			other.reopen()
			other.blocks(1)
			require.NoError(t, other.db.Close())
			n := at7.copyTo(t)
			n.takeApp(other)
			if lost {
				require.NoError(t, os.RemoveAll(filepath.Join(n.dir, journalDir)))
			}
			n.requireSwitch()
		})
	}
	t.Run("abandoned block, then the shadow runs again", func(t *testing.T) {
		n := at7.copyTo(t)
		n.takeApp(at6)
		n.time = n.time.Add(time.Hour)
		n.reopen()
		s := n.startUnchecked()
		n.blocks(3)
		n.stopCaughtUp(s)
		require.NoError(t, n.db.Close())
		n.requireSwitch()
	})
}

// The flat database fails at the last block, or a few blocks before it, and the
// next start finds what the failed process left.
func TestReviewCopyGivenUpIsFoundAgain(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	for _, after := range []int{0, 3} {
		t.Run(fmt.Sprintf("%d blocks before the last", after), func(t *testing.T) {
			armed := failWrites(t, "flat.db", errors.New("planted"))
			n := newNode(t)
			n.blocks(2)
			s := n.startUnchecked()
			n.blocks(2)
			n.requireFollowing(s)
			armed.Store(true)
			n.blocks(1)
			<-s.guard.failed
			n.blocks(after)
			_ = s.Stop()
			require.NoError(t, n.db.Close())
			armed.Store(false)
			n.copyTo(t).requireSwitch() // this process holds the lock of the first
		})
	}
}

// Finish stops between its two last writes, or a rebuild is cut off, and the
// node goes on under a later switch height.
func TestReviewTwoSwitchHeights(t *testing.T) {
	first := newNode(t)
	first.blocks(2)
	s := first.startUnchecked()
	first.blocks(1)
	first.requireFollowing(s)
	first.blocks(switchAt - 1 - 3)
	first.stopCaughtUp(s)
	require.NoError(t, first.db.Close())

	for _, step := range []string{"handed off", "finishing", "discarded", "import copy", "import verify", "imported", "adopted"} {
		for _, shadow := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s, shadow %v", step, shadow), func(t *testing.T) {
				n := first.copyTo(t)
				switch step {
				case "handed off":
					flat, err := choose(n.dir, switchAt)
					require.NoError(t, err)
					require.True(t, flat)
					n.editFlat(func(db *pebble.DB) {
						require.NoError(t, db.Delete(flatMeta("switch/height"), pebble.Sync))
					})
				case "finishing":
					killAt(t, n.dir, step)
				default:
					require.NoError(t, os.RemoveAll(filepath.Join(n.dir, journalDir)))
					killAt(t, n.dir, step)
				}
				n.reopen()
				if shadow {
					s := n.startUnchecked()
					n.blocks(3)
					n.stopCaughtUp(s)
				} else {
					n.blocks(3)
				}
				require.NoError(t, n.db.Close())
				n.requireSwitch()
			})
		}
	}
}

func flatMeta(name string) []byte { return flat.MetaKey(name) }

func (n *node) editFlat(edit func(*pebble.DB)) {
	db, raw, err := (&Shadow{dataDir: n.dir}).openFlat()
	require.NoError(n.t, err)
	edit(raw)
	require.NoError(n.t, db.Close())
}

// A rebuild is cut off and application.db is then restored with another commit
// at the same height. The new import must start over.
func TestReviewRebuildContinuesOnAnotherCommit(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 1)
	require.NoError(t, n.db.Close())
	killAt(t, n.dir, "import verify")

	other := newNode(t)
	other.time = other.time.Add(24 * time.Hour)
	other.blocks(switchAt - 1)
	require.NotEqual(t, n.app.LastCommitID(), other.app.LastCommitID())
	require.NoError(t, other.db.Close())
	n.takeApp(other)
	n.requireSwitch()
}

// A table of the copy is damaged after its records were written.
func TestReviewDamagedTable(t *testing.T) {
	for _, planned := range []int64{0, switchAt} {
		t.Run(fmt.Sprintf("switch planned at %d", planned), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			s, err := Start(n.app, n.db, n.dir, planned, log.NewNopLogger())
			require.NoError(t, err)
			n.blocks(3)
			n.stopCaughtUp(s)
			require.NoError(t, n.db.Close())
			if planned != 0 { // the check may not have ended before Stop
				n.editFlat(func(db *pebble.DB) {
					mark, err := verify.Check(t.Context(), db, 1)
					require.NoError(t, err)
					require.NoError(t, mark.Save(db))
				})
			}
			n.editFlat(func(db *pebble.DB) {
				require.NoError(t, db.Compact([]byte{0}, []byte{0xFF}, false))
			})
			tables, err := filepath.Glob(filepath.Join(n.dir, "flat.db", "*.sst"))
			require.NoError(t, err)
			require.NotEmpty(t, tables)
			for _, table := range tables {
				f, err := os.OpenFile(table, os.O_RDWR, 0)
				require.NoError(t, err)
				_, err = f.WriteAt([]byte("damaged"), 50) // in the first block: live records
				require.NoError(t, err)
				require.NoError(t, f.Close())
			}
			n.requireSwitch()
		})
	}
}

// The gate stops the node while the import of U-1 runs. After the switch the
// data directory must not keep files that only the copy needed.
func TestReviewFilesLeftAfterTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(switchAt - 2)
	reached, release := make(chan struct{}), make(chan struct{})
	atStep = func(step string) {
		if step == "importing" {
			close(reached)
			<-release
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	s := n.startUnchecked()
	n.blocks(1)
	<-reached
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	time.Sleep(50 * time.Millisecond)
	close(release)
	require.NoError(t, <-stopped)
	require.NoError(t, n.db.Close())
	require.DirExists(t, s.path(checkpointName))
	atStep = func(string) {}
	n.requireSwitch()
	for _, name := range []string{"flat-source.db", "flat-journal.db"} {
		if _, err := os.Stat(filepath.Join(n.dir, name)); err == nil {
			t.Errorf("%s is left", name)
		}
	}
}

// upgraded reports a set of stores that differs from the last commit, as after a
// chain upgrade, and calls attached at that moment.
type upgraded struct {
	*rootmulti.Store
	attached func()
}

func (u upgraded) GetCommitInfo(height int64) (*types.CommitInfo, error) {
	u.attached()
	info, err := u.Store.GetCommitInfo(height)
	if err == nil {
		info.StoreInfos = info.StoreInfos[1:]
	}
	return info, err
}

type upgradedApp struct{ base *baseapp.BaseApp }

func (a upgradedApp) GetBaseApp() *baseapp.BaseApp { return a.base }

// The stores changed, so Start closes the journal, whose disk fails then.
func TestReviewStartDoesNotWaitForTheJournal(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	armed := failWrites(t, journalDir, syscall.EIO)
	n := newNode(t)
	n.blocks(3)
	base := baseapp.NewBaseApp("upgraded", log.NewNopLogger(), dbm.NewMemDB(), nil)
	base.SetCMS(upgraded{n.app.CommitMultiStore().(*rootmulti.Store), func() { armed.Store(true) }})
	started := make(chan error, 1)
	go func() {
		_, err := Start(upgradedApp{base}, n.db, n.dir, 0, log.NewNopLogger())
		started <- err
	}()
	select {
	case err := <-started:
		require.NoError(t, err)
	case <-time.After(20 * time.Second):
		t.Fatal("Start did not return, so the node does not start")
	}
	require.True(t, armed.Load())
}

// A node on IAVL, without any flag, whose flat.db is on a disk that fails.
func TestReviewStartOnIAVLWithAFailingCopy(t *testing.T) {
	armed := failWrites(t, "flat.db", syscall.EIO)
	n := newNode(t)
	n.blocks(2)
	s := n.startUnchecked()
	n.blocks(2)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	armed.Store(true)
	flat, err := choose(n.dir, 0)
	require.NoError(t, err)
	require.False(t, flat)
}

// An unfinished import must not resume at a height that was rolled back.
func TestReviewUnfinishedImport(t *testing.T) {
	for _, rollback := range []bool{false, true} {
		t.Run(fmt.Sprintf("rollback=%t", rollback), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			require.NoError(t, n.db.Close())
			at2 := n.copyTo(t)
			n.reopen()

			// Stop while the import of block 3 is unfinished.
			reached, release := holdAt(t, "importing")
			defer release()
			s := n.start()
			n.blocks(1)
			<-reached
			previous := n.app.LastCommitID()
			s.cancel()
			release()
			require.NoError(t, s.Stop())
			require.DirExists(t, s.path(checkpointName))
			imported, height, err := s.copied()
			require.NoError(t, err)
			require.Equal(t, previous, imported)
			require.Zero(t, height)
			require.NoError(t, n.db.Close())

			if rollback {
				n.takeApp(at2)
				n.time = n.time.Add(time.Hour)
			}
			n.reopen()
			_, release2 := holdAt(t, "importing")
			defer release2()
			s = n.start()
			n.blocks(1)
			if rollback {
				require.NotEqual(t, previous.Hash, n.app.LastCommitID().Hash)
			}
			release2()

			n.stopCaughtUp(s) // compares every record with IAVL
			require.NoFileExists(t, filepath.Join(n.dir, differsFile))
			require.EqualValues(t, 3, n.importHeight(s))
		})
	}
}
