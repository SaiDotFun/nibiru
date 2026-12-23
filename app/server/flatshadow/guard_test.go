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

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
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

func setTime(t *testing.T, limit *time.Duration, value time.Duration) {
	old := *limit
	*limit = value
	t.Cleanup(func() { *limit = old })
}

func (n *node) startLogged() (*Shadow, *errorLog) {
	l := &errorLog{Logger: log.NewNopLogger()}
	s, err := Start(n.app, n.db, n.dir, false, l)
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
		{"the journal is always slow", func(s *Shadow, _ *disk) {
			for i := range s.sink.waits { // a hundred blocks just below the limit
				s.sink.waits[i] = recentLimit / 100
				s.sink.recent += recentLimit / 100
			}
			s.sink.append = func(e journal.Entry) error {
				time.Sleep(recentLimit/100 + 20*time.Millisecond)
				return s.journal.Append(e)
			}
		}, "held up the last 100 blocks", false},
		{"the journal hangs", func(s *Shadow, _ *disk) {
			s.sink.append = func(journal.Entry) error { <-release; return nil }
		}, "took more than", false},
		{"the disk is nearly full", func(_ *Shadow, d *disk) { d.free.Store(freeToKeep - 1) }, "not enough free disk space", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := newDisk(t, freeToImport)
			n := newNode(t)
			n.blocks(2)
			s, l := n.startLogged()
			n.blocks(1)
			require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)

			if tc.name != "the journal is always slow" { // a busy machine must not reach this limit first
				setTime(t, &commitLimit, 200*time.Millisecond)
			}
			tc.fail(s, d)
			begun := time.Now()
			n.blocks(1)
			require.Less(t, time.Since(begun), 2*time.Second)
			<-s.guard.failed
			begun = time.Now()
			n.blocks(5)
			require.Less(t, time.Since(begun), 2*time.Second, "the limit applies once")
			require.EqualValues(t, 9, n.app.LastBlockHeight())
			require.NotEmpty(t, s.Note())
			begun = time.Now()
			require.NoError(t, s.Stop())
			require.Less(t, time.Since(begun), 3*time.Second)
			l.requireOne(t, tc.reason)
			if tc.deleted {
				n.requireNoCopy()
			}

			if tc.name == "the journal hangs" {
				return // this process still holds the journal's lock
			}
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

// The write of block N can finish after the node has stopped waiting for it.
func TestALateJournalWrite(t *testing.T) {
	for _, more := range []int{0, 1} {
		t.Run(fmt.Sprintf("%d blocks later", more), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			s, _ := n.startLogged()
			n.blocks(1)
			require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
			s.sink.append = func(e journal.Entry) error {
				time.Sleep(200 * time.Millisecond)
				return s.journal.Append(e)
			}
			setTime(t, &commitLimit, 50*time.Millisecond)
			late := n.height + 1
			n.blocks(1)
			require.ErrorContains(t, s.guard.Err(), "took more than")
			n.blocks(more)
			require.NoError(t, s.Stop())
			_, tip, ok := s.journal.Range()
			require.True(t, ok)
			require.Equal(t, late, tip, "the write did finish")

			setTime(t, &commitLimit, time.Minute) // only the write above is meant to be late
			n.restart()
			s, l := n.startLogged()
			l.showOnFailure(t)
			n.blocks(1)
			n.stopCaughtUp(s) // compares every record with IAVL
			if more == 0 {
				require.Empty(t, l.errors, "the copy was complete")
			} else {
				require.Len(t, l.errors, 1)
				require.Contains(t, l.errors[0], "rebuilding the flat copy")
			}
		})
	}
}

// One late write is enough to give up a copy that is being rebuilt. The error
// must say so, because the copy then stays behind until the node restarts.
func TestALateWriteDuringTheRebuild(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	n.stopCaughtUp(s)
	n.restart()
	n.blocks(1) // without the shadow, so the next start rebuilds the copy
	n.restart()
	s, l := n.startLogged()
	l.showOnFailure(t)
	setTime(t, &commitLimit, 50*time.Millisecond)
	s.sink.append = func(e journal.Entry) error {
		time.Sleep(200 * time.Millisecond)
		return s.journal.Append(e)
	}
	n.blocks(1)
	require.ErrorContains(t, s.guard.Err(), "took more than")
	require.NotEmpty(t, s.Note())
	require.NoError(t, s.Stop())

	setTime(t, &commitLimit, time.Minute)
	n.restart()
	s = n.start()
	n.blocks(1)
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
	require.NoError(t, s.Stop())
	l.requireOne(t, "no space left on device; restart the node to free the space")
	n.requireNoCopy()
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
