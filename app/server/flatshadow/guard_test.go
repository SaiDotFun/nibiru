//go:build pebbledb

package flatshadow

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// errorLog keeps the errors that a shadow logs.
type errorLog struct {
	log.Logger
	mu     sync.Mutex
	errors []string
}

func (l *errorLog) With(...any) log.Logger { return l }

func (l *errorLog) Error(msg string, kv ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.errors = append(l.errors, fmt.Sprint(append([]any{msg}, kv...)...))
}

// showOnFailure prints why a copy stopped when the test waits for it in vain.
func (l *errorLog) showOnFailure(t *testing.T) {
	t.Cleanup(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		if t.Failed() {
			t.Logf("errors of the copy: %q", l.errors)
		}
	})
}

func (l *errorLog) requireOne(t *testing.T, reason string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	require.Len(t, l.errors, 1)
	require.Contains(t, l.errors[0], "the node is not affected")
	require.Contains(t, l.errors[0], reason)
}

// disk reports a chosen amount of free space.
type disk struct {
	vfs.FS
	free atomic.Uint64
}

func (d *disk) GetDiskUsage(string) (vfs.DiskUsage, error) {
	return vfs.DiskUsage{AvailBytes: d.free.Load()}, nil
}

func newDisk(t *testing.T, free uint64) *disk {
	d := &disk{FS: vfs.Default}
	d.free.Store(free)
	vfs.Default = d
	t.Cleanup(func() { vfs.Default = d.FS })
	return d
}

func setTime(t *testing.T, limit *time.Duration, value time.Duration) { setLimit(t, limit, value) }

func setLimit[T any](t *testing.T, limit *T, value T) {
	old := *limit
	*limit = value
	t.Cleanup(func() { *limit = old })
}

func (n *node) startLogged() (*Shadow, *errorLog) {
	l := &errorLog{Logger: log.NewNopLogger()}
	s, err := Start(n.app, n.db, n.dir, 0, l)
	require.NoError(n.t, err)
	return s, l
}

func (n *node) requireNoCopy() {
	for _, name := range []string{"flat.db", "flat-source.db", "flat-discarded.db", journalDir} {
		require.NoDirExists(n.t, filepath.Join(n.dir, name))
	}
}

// requireStateSurvives opens application.db again and runs a block on it.
func (n *node) requireStateSurvives() {
	n.t.Helper()
	last := n.app.LastCommitID()
	n.restart()
	require.Equal(n.t, last, n.app.LastCommitID())
	n.blocks(1)
	require.NoError(n.t, n.db.Close())
}

// Whatever fails, the node commits its blocks in time, the log has one error,
// and a later start builds a new copy.
func TestAFailingCopyIsGivenUp(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	setTime(t, &reportEvery, 10*time.Millisecond)
	writing := make(chan struct{})
	release := make(chan struct{})
	defer close(release)
	for _, tc := range []struct {
		name    string
		fail    func(*Shadow, *disk)
		reason  string
		deleted bool
	}{
		{"the journal is full", func(s *Shadow, _ *disk) {
			s.sink.append = func(journal.Entry) error { return fmt.Errorf("%w: planted", journal.ErrFull) }
		}, "size limit", true},
		{"the journal returns an error", func(s *Shadow, _ *disk) {
			s.sink.append = func(journal.Entry) error { return errors.New("planted") }
		}, "planted", false},
		{"the journal panics", func(s *Shadow, _ *disk) {
			s.sink.append = func(journal.Entry) error { panic("planted") }
		}, "panic: planted", false},
		{"the journal hangs", func(s *Shadow, _ *disk) {
			maxQueuedBlocks = 1
			s.sink.append = func(journal.Entry) error { close(writing); <-release; return nil }
		}, "the journal is too slow", false},
		{"the disk is nearly full", func(_ *Shadow, d *disk) { d.free.Store(freeToKeep - 1) }, "not enough free disk space", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDisk(t, freeToImport)
			n := newNode(t)
			n.blocks(2)
			s, l := n.startLogged()
			n.blocks(1)
			require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)

			setTime(t, &commitLimit, 200*time.Millisecond)
			setLimit(t, &maxQueuedBlocks, maxQueuedBlocks)
			tc.fail(s, d)
			begun := time.Now()
			n.blocks(1)
			if tc.name == "the journal hangs" {
				<-writing
			}
			n.blocks(1)
			require.Less(t, time.Since(begun), 2*time.Second)
			<-s.guard.failed
			begun = time.Now()
			n.blocks(5)
			require.Less(t, time.Since(begun), 2*time.Second, "nothing waits any more")
			require.EqualValues(t, 10, n.app.LastBlockHeight())
			require.NotEmpty(t, s.Note())
			begun = time.Now()
			err := s.Stop()
			require.Less(t, time.Since(begun), 3*time.Second)
			l.requireOne(t, tc.reason)
			if tc.deleted {
				n.requireNoCopy()
			}

			if tc.name == "the journal hangs" {
				require.ErrorContains(t, err, "did not stop")
				return // this process still holds the journal's lock
			}
			require.NoError(t, err)
			setTime(t, &commitLimit, time.Minute)
			d.free.Store(freeToImport)
			n.restart()
			s, l = n.startLogged()
			l.showOnFailure(t)
			n.blocks(2)
			n.stopCaughtUp(s)
			for _, line := range l.errors {
				require.Contains(t, line, "rebuilding the flat copy", "it must notice the missing blocks")
			}
		})
	}
}

// hold makes the journal's writes wait until release is called. It returns the
// heights that were written, to be read after the shadow has stopped.
func hold(t *testing.T, s *Shadow) (release func(), written *[]int64) {
	setTime(t, &commitLimit, 10*time.Millisecond)
	held := make(chan struct{})
	release = sync.OnceFunc(func() { close(held) })
	t.Cleanup(release)
	written = new([]int64)
	s.sink.append = func(e journal.Entry) error {
		<-held
		*written = append(*written, e.Height())
		return s.journal.Append(e)
	}
	return release, written
}

func (n *node) startFollowing() (*Shadow, *errorLog) {
	s, l := n.startLogged()
	l.showOnFailure(n.t)
	n.blocks(1)
	require.Eventually(n.t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
	return s, l
}

// Blocks that the journal does not take in time wait in memory, and the copy gets
// them in order, also if the node stops meanwhile.
func TestLateBlocksWaitInOrder(t *testing.T) {
	for _, stop := range []bool{false, true} {
		t.Run(fmt.Sprintf("stop=%t", stop), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			s, l := n.startFollowing()
			release, written := hold(t, s)
			first := n.height + 1
			n.blocks(3)
			require.NoError(t, s.guard.Err())
			blocks, height := s.sink.behind()
			require.Equal(t, 3, blocks)
			require.Equal(t, n.height, height)
			require.Contains(t, s.Note(), "3 blocks still wait")
			status := s.status()
			require.False(t, status.Ready)
			require.Equal(t, n.height, status.NodeHeight)
			require.Contains(t, status.Missing, "wait in memory")

			if stop {
				time.AfterFunc(200*time.Millisecond, release)
				require.NoError(t, s.Stop())
			} else {
				release()
				require.Eventually(t, func() bool { return s.Note() == "" }, time.Minute, time.Millisecond)
				n.stopCaughtUp(s) // compares every record with IAVL
			}
			require.Equal(t, []int64{first, first + 1, first + 2}, *written)

			setTime(t, &commitLimit, time.Minute)
			n.restart()
			s, l2 := n.startLogged()
			n.blocks(1)
			n.stopCaughtUp(s)
			require.Empty(t, append(l.errors, l2.errors...), "the copy was complete")
		})
	}
}

// If the node stops without its queued blocks, the next start sees that the
// journal lacks them and imports again.
func TestQueuedBlocksAreLost(t *testing.T) {
	importsAgain := func(t *testing.T, n *node) {
		setTime(t, &commitLimit, time.Minute)
		s, l := n.startLogged()
		n.blocks(1)
		n.stopCaughtUp(s)
		require.Greater(t, n.importHeight(s), int64(3))
		require.Len(t, l.errors, 1)
		require.Contains(t, l.errors[0], "rebuilding the flat copy")
	}
	t.Run("the disk is too slow for the stop", func(t *testing.T) {
		n := newNode(t)
		n.blocks(2)
		s, l := n.startFollowing()
		release, written := hold(t, s)
		first := n.height + 1
		n.blocks(2)
		setTime(t, &stopLimit, 2*time.Second)
		time.AfterFunc(3*time.Second, release) // late, after the stop has given up on the queue
		require.NoError(t, s.Stop())
		require.Equal(t, []int64{first}, *written)
		require.Len(t, l.errors, 1)
		require.Contains(t, l.errors[0], "the next start imports the state again")
		n.restart()
		importsAgain(t, n)
	})
	t.Run("kill", func(t *testing.T) {
		n := newNode(t)
		n.blocks(2)
		s, _ := n.startFollowing()
		release, _ := hold(t, s)
		n.blocks(2)
		killed := n.in(t.TempDir()) // the files as a kill leaves them
		require.NoError(t, os.CopyFS(killed.dir, os.DirFS(n.dir)))
		release()
		require.NoError(t, s.Stop())
		require.NoError(t, n.db.Close())
		killed.openDB()
		killed.app = app.NewNibiruApp(log.NewNopLogger(), killed.db, nil, true, sims.EmptyAppOptions{})
		require.Equal(t, killed.height, killed.app.LastBlockHeight())
		importsAgain(t, killed)
	})
}

// A journal that is always slow costs the node recentLimit in a hundred blocks.
func TestCommitsStopWaitingForASlowJournal(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s, _ := n.startFollowing()
	release, _ := hold(t, s)
	setTime(t, &commitLimit, time.Hour)
	for i := range s.sink.waits {
		s.sink.waits[i] = recentLimit / 100
	}
	s.sink.recent = recentLimit
	n.blocks(1) // hangs if it waits
	blocks, _ := s.sink.behind()
	require.Equal(t, 1, blocks)
	require.Less(t, s.sink.recent, recentLimit, "later commits wait again")
	release()
	n.stopCaughtUp(s)
}

// The queue has a bound in blocks and in bytes, and shares no memory with the node.
func TestQueueBounds(t *testing.T) {
	setTime(t, &commitLimit, time.Millisecond)
	entry := func(height int64) journal.Entry {
		return journal.Entry{
			Header: tmproto.Header{Height: height, AppHash: []byte("parent")}, BlockHash: []byte("hash"), Root: []byte("root"),
			Stores: []journal.StoreWrites{{Store: "bank", Writes: []journal.Write{
				{Key: []byte("key"), New: flat.Value{Present: true, Bytes: make([]byte, 1000)}},
				{Key: []byte("removed")},
			}}},
		}
	}
	for name, set := range map[string]func(*testing.T){
		"blocks": func(t *testing.T) { setLimit(t, &maxQueuedBlocks, 3) },
		"bytes":  func(t *testing.T) { setLimit(t, &maxQueuedBytes, 4000) },
	} {
		t.Run(name, func(t *testing.T) {
			set(t)
			held, got := make(chan struct{}), make(chan journal.Entry, 3)
			s := &sink{guard: newGuard(), append: func(e journal.Entry) error { <-held; got <- e; return nil }}
			for height := range int64(3) {
				e := entry(height + 1)
				require.NoError(t, s.Append(e))
				for _, b := range [][]byte{e.Header.AppHash, e.BlockHash, e.Root, e.Stores[0].Writes[0].Key, e.Stores[0].Writes[0].New.Bytes} {
					b[0] = 'X' // the node goes on
				}
				e.Stores[0].Writes[1] = journal.Write{}
			}
			require.NoError(t, s.Err())
			close(held)
			for height := range int64(3) {
				require.Equal(t, entry(height+1), <-got)
			}
			require.True(t, s.idle(time.After(time.Minute)))

			held = make(chan struct{})
			defer close(held)
			for height := range int64(3) {
				require.NoError(t, s.Append(entry(height+4)))
			}
			require.ErrorContains(t, s.Append(entry(7)), "the journal is too slow: 3 blocks")
			require.Error(t, s.Err())
		})
	}
}

// A late write does not cost a copy that is being rebuilt.
func TestALateWriteDuringTheRebuild(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	n.stopCaughtUp(s)
	n.restart()
	n.blocks(1) // without the shadow, so the next start rebuilds the copy
	n.restart()
	s, _ = n.startLogged()
	release, _ := hold(t, s)
	n.blocks(2)
	require.NoError(t, s.guard.Err())
	release()
	n.stopCaughtUp(s)
}

// A copy that hangs without an error is reported, again and again. The note, which
// the node asks for inside its last commit before the switch, does not wait for it.
func TestACopyThatHangs(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	reached, release := make(chan struct{}), make(chan struct{})
	real := vfs.Default
	t.Cleanup(func() { vfs.Default = real })
	var armed atomic.Bool
	var once sync.Once
	vfs.Default = errorfs.Wrap(real, errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if armed.Load() && op == errorfs.OpFileWrite && strings.Contains(path, "flat.db") {
			once.Do(func() { close(reached) })
			<-release // a disk that hangs, without an error
		}
		return nil
	}))
	setTime(t, &reportEvery, 10*time.Millisecond)
	setTime(t, &remindEvery, 200*time.Millisecond)
	n := newNode(t)
	n.blocks(2)
	s, l := n.startLogged()
	n.blocks(1)
	require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
	time.Sleep(50 * time.Millisecond) // for the next report
	said := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return strings.Count(strings.Join(l.errors, "\n"), "stands still")
	}
	before := said() // a busy machine can take long to import
	time.Sleep(500 * time.Millisecond)
	require.Equal(t, before, said(), "it waits for the node")
	armed.Store(true)
	n.blocks(1)
	<-reached
	require.Eventually(t, func() bool { return said() > before+1 }, time.Minute, time.Millisecond,
		"nothing says that the copy hangs")
	noted := make(chan string, 1)
	go func() { noted <- s.Note() }()
	select {
	case note := <-noted:
		require.Empty(t, note)
	case <-time.After(10 * time.Second):
		t.Error("the note waits for the copy")
	}
	close(release)
	require.NoError(t, s.Stop())
}

func TestTheErrorIsRepeated(t *testing.T) {
	setTime(t, &remindEvery, 10*time.Millisecond)
	n := newNode(t)
	n.blocks(2)
	s, l := n.startLogged()
	s.guard.fail(errors.New("planted"))
	count := func() int {
		l.mu.Lock()
		defer l.mu.Unlock()
		return len(l.errors)
	}
	require.Eventually(t, func() bool { return count() > 3 }, time.Minute, time.Millisecond)
	require.NoError(t, s.Stop())
	time.Sleep(50 * time.Millisecond)
	stopped := count()
	time.Sleep(50 * time.Millisecond)
	require.Equal(t, stopped, count())
	require.Contains(t, l.errors[1], "restart the node to import it again")
}

// At the switch height a copy that was given up is imported again, and a disk
// that is too full for that stops the start with advice.
func TestSwitchAfterTheCopyWasGivenUp(t *testing.T) {
	d := newDisk(t, freeToImport)
	n := newNode(t)
	n.blocks(2)
	s, _ := n.startLogged()
	n.blocks(1)
	require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
	s.sink.append = func(journal.Entry) error { return errors.New("planted") }
	n.blocks(1)
	require.NoError(t, s.Stop())
	require.NoError(t, n.db.Close())

	d.free.Store(freeToImport - 1)
	_, err := choose(n.dir, n.height+1)
	require.ErrorContains(t, err, "Nothing is lost")
	require.ErrorContains(t, err, "start the node again")
	require.ErrorIs(t, err, errLowDisk)
	flat, err := choose(n.dir, 0)
	require.NoError(t, err)
	require.False(t, flat)

	// A journal that does not open costs the copy, not the switch.
	manifests, err := filepath.Glob(filepath.Join(n.dir, journalDir, "MANIFEST-*"))
	require.NoError(t, err)
	require.NotEmpty(t, manifests)
	for _, file := range manifests {
		require.NoError(t, os.Remove(file))
	}

	d.free.Store(freeToImport)
	flat, err = choose(n.dir, n.height+1)
	require.NoError(t, err)
	require.True(t, flat)
}

func TestNoCopyWithoutFreeSpace(t *testing.T) {
	newDisk(t, freeToImport-1)
	n := newNode(t)
	n.blocks(2)
	s, l := n.startLogged()
	l.requireOne(t, "not enough free disk space")
	n.requireNoCopy()
	n.blocks(2)
	require.Zero(t, s.Height())
	require.NotEmpty(t, s.Note())
	require.NoError(t, s.Stop())
}

func TestTheDiskFillsDuringTheImport(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	armed := failWrites(t, "flat.db", syscall.ENOSPC)
	atStep = func(step string) { armed.Store(step == "importing" || armed.Load()) }
	t.Cleanup(func() { atStep = func(string) {} })
	n := newNode(t)
	n.blocks(2)
	s, l := n.startLogged()
	n.blocks(1)
	<-s.guard.failed
	n.blocks(3)
	require.ErrorContains(t, s.Stop(), "did not stop")
	require.Len(t, l.errors, 2)
	require.Contains(t, l.errors[0], "no space left on device; restart the node before cleaning up the copy")
	require.Contains(t, l.errors[1], "databases may still be open")
	require.DirExists(t, s.path(flatName))
	require.DirExists(t, s.path(checkpointName))
	n.requireStateSurvives()
}

// SIGTERM ends in Stop. It must not wait for the import, which goes on later.
func TestStopDuringTheImport(t *testing.T) {
	n := newNode(t)
	for _, key := range n.app.GetStoreKeys() {
		if key.Name() == "upgrade" {
			store := n.app.CommitMultiStore().GetCommitKVStore(key).(types.KVStore)
			for i := range 200_000 {
				store.Set(fmt.Appendf([]byte{0xEE}, "%08d", i), make([]byte, 100))
			}
		}
	}
	n.blocks(2)
	importing := make(chan struct{}, 1)
	atStep = func(step string) {
		if step == "importing" {
			importing <- struct{}{}
		}
	}
	t.Cleanup(func() { atStep = func(string) {} })
	s, l := n.startLogged()
	n.blocks(1)
	<-importing
	time.Sleep(20 * time.Millisecond)
	begun := time.Now()
	require.NoError(t, s.Stop())
	took := time.Since(begun)
	t.Logf("stopped after %s", took)
	require.Zero(t, s.Height(), "the import had not finished")
	require.Less(t, took, stopLimit)
	require.Empty(t, l.errors)

	n.restart()
	s, _ = n.startLogged()
	n.blocks(1)
	n.stopCaughtUp(s)
	<-importing
}

func TestDiscardRefusesANodesState(t *testing.T) {
	for _, mark := range []string{"", usedFile} {
		dir := t.TempDir()
		s := &Shadow{dataDir: dir}
		require.NoError(t, os.Mkdir(s.path(flatName), 0o755))
		if mark != "" {
			require.NoError(t, os.WriteFile(filepath.Join(dir, ownedFile), nil, 0o600))
			require.NoError(t, os.WriteFile(filepath.Join(dir, mark), nil, 0o600))
		}
		require.ErrorContains(t, s.discard(), "not a copy that may be deleted")
		require.ErrorContains(t, s.free(), "not a copy that may be deleted")
		require.DirExists(t, s.path(flatName))
	}
}

// A timeout in Stop must not turn a live copy or journal into a closed one.
func TestStopWhileDatabaseIsBusy(t *testing.T) {
	for _, step := range []string{"importing", "comparing", "journal"} {
		t.Run(step, func(t *testing.T) {
			setTime(t, &stopLimit, 50*time.Millisecond)
			n := newNode(t)
			n.blocks(2)
			reached, release := holdAt(t, step)
			defer release()
			var s *Shadow
			if step == "journal" {
				s, _ = n.startFollowing()
				setTime(t, &commitLimit, 10*time.Millisecond)
				s.sink.append = func(e journal.Entry) error {
					atStep("journal")
					return s.journal.Append(e)
				}
			} else {
				s = n.start()
			}
			n.blocks(1)
			<-reached
			first := s.Stop()
			release()
			require.ErrorContains(t, first, "did not stop")
			select {
			case <-s.done:
			case <-time.After(time.Minute):
				t.Fatal("shutdown did not finish after the disk resumed")
			}
			require.NoError(t, s.Stop())

			db, _, err := s.openFlat()
			require.NoError(t, err)
			require.NoError(t, db.Close())
			j, err := journal.Open(filepath.Join(n.dir, journalDir), s.guard.options())
			require.NoError(t, err)
			require.NoError(t, j.Close())
			require.NoError(t, n.db.Close())
		})
	}
}

// A failed diagnostic must prevent adoption even when an active writer keeps
// the supervisor from deleting the copy.
func TestFailedMarkerWhileJournalBusy(t *testing.T) {
	setTime(t, &stopLimit, 500*time.Millisecond)
	n := newNode(t)
	n.blocks(2)
	s, _ := n.startFollowing()
	reached, release := holdAt(t, "journal")
	defer release()
	setTime(t, &commitLimit, 10*time.Millisecond)
	s.sink.append = func(e journal.Entry) error {
		atStep("journal")
		return s.journal.Append(e)
	}
	n.blocks(1)
	<-reached
	s.guard.fail(s.keepRefusal(syscall.ENOSPC))
	require.ErrorContains(t, s.Stop(), "did not stop")
	require.DirExists(t, s.path(flatName))
	require.DirExists(t, filepath.Join(n.dir, journalDir))
	require.ErrorContains(t, s.refuseDiffers(), differsFile)

	release()
	require.True(t, s.sink.idle(time.After(time.Minute)))
	require.NoError(t, s.journal.Close())
	require.NoError(t, n.db.Close())
	flat, err := choose(n.dir, n.height+1)
	require.ErrorContains(t, err, differsFile)
	require.False(t, flat)
	_, err = OpenStore(n.dir, false, log.NewNopLogger())
	require.ErrorContains(t, err, differsFile)
}

func TestUnreadableRefusalMarker(t *testing.T) {
	s := &Shadow{dataDir: t.TempDir()}
	require.NoError(t, s.claim())
	// The directory entry exists but its target is on a missing volume.
	require.NoError(t, os.Symlink("missing/marker", filepath.Join(s.dataDir, differsFile)))
	require.Error(t, s.markDiffers(errors.New("mismatch")))
	require.ErrorContains(t, s.refuseDiffers(), differsFile)
}
