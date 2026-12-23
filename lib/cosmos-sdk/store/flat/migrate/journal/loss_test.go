package journal

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// accept does what a node does before it trusts a copy: open the journal,
// recover, catch up, and ask Ready.
func accept(fs vfs.FS, source, imported types.CommitID, target *rootmulti.Store) error {
	j, err := Open("/journal", &pebble.Options{FS: fs})
	if err != nil {
		return err
	}
	defer j.Close()
	if err := j.Recover(source, imported, target.LastCommitID().Version); err != nil {
		return err
	}
	replayer := NewReplayer(j, target, testKeys, imported)
	if target.LastCommitID().Version < source.Version {
		if _, err := replayer.CatchUp(context.Background()); err != nil {
			return err
		}
	}
	return replayer.Ready(source)
}

// TestLostRecordsAreNeverAccepted removes every possible set of records from the
// journal of a node, whatever caused the loss: a gap at the end, in the middle,
// at the start, a lost base, or everything. For a copy at every height, the
// result is an error or exactly the state of the source.
func TestLostRecordsAreNeverAccepted(t *testing.T) {
	const blocks, importAt = 5, 2
	full := vfs.NewMem()
	j := openMem(t, full)
	src := newChain(t, dbm.NewMemDB(), j)
	ids := []types.CommitID{{}}
	for range blocks {
		ids = append(ids, src.commit(t))
	}
	copyAt := func(height int64) *rootmulti.Store {
		target := newRoot(t, dbm.NewMemDB())
		replayer := NewReplayer(j, target, testKeys, types.CommitID{})
		for target.LastCommitID().Version < height {
			e, err := j.At(target.LastCommitID().Version + 1)
			require.NoError(t, err)
			require.NoError(t, replayer.apply(e))
		}
		return target
	}
	keys := [][]byte{baseKey}
	for h := int64(1); h <= blocks; h++ {
		keys = append(keys, entryKey(h))
	}

	accepted := 0
	for lost := range 1 << len(keys) {
		fs := vfs.NewMem()
		db, err := pebble.Open("/journal", &pebble.Options{FS: fs})
		require.NoError(t, err)
		for i, key := range keys {
			if lost&(1<<i) == 0 {
				value, closer, err := j.db.Get(key)
				require.NoError(t, err)
				require.NoError(t, db.Set(key, value, pebble.NoSync))
				require.NoError(t, closer.Close())
			}
		}
		require.NoError(t, db.Close())
		for height := int64(importAt); height <= blocks; height++ {
			for _, imported := range []types.CommitID{ids[importAt], ids[height]} {
				target := copyAt(height)
				err := accept(fs, ids[blocks], imported, target)
				if err == nil {
					accepted++
					require.Equal(t, ids[blocks].Version, target.LastCommitID().Version)
					require.Equal(t, dump(src.root), dump(target), "lost %b, copy at %d", lost, height)
				}
				tipLost := lost&(1<<blocks) != 0
				fresh := imported.Version == blocks
				if tipLost && !fresh {
					require.Error(t, err, "lost %b, copy at %d", lost, height)
				}
			}
		}
	}
	require.NoError(t, j.Close())
	require.Positive(t, accepted)
	t.Logf("%d of %d cases accepted", accepted, 8<<len(keys))
}

// TestCopyBelowPrunedJournal: the journal dropped a block that the copy then lost.
func TestCopyBelowPrunedJournal(t *testing.T) {
	fs := vfs.NewMem()
	j := openMem(t, fs)
	src, target := newChain(t, dbm.NewMemDB(), j), newRoot(t, dbm.NewMemDB())
	for range 3 {
		src.commit(t)
	}
	_, err := NewReplayer(j, target, testKeys, types.CommitID{}).CatchUp(context.Background())
	require.NoError(t, err)
	src.commit(t)
	src.commit(t)
	require.NoError(t, j.Prune(4))
	require.NoError(t, j.Close())
	require.ErrorIs(t, accept(fs, src.root.LastCommitID(), types.CommitID{}, target), ErrGap)
}

var errDisk = errors.New("no space left on device")

// badDisk fails a write once left more have succeeded. Reads go on working.
type badDisk struct {
	left atomic.Int64
	// once lets later writes succeed. Otherwise the disk stays full.
	once bool
	// stopped, if set, is closed at the failure, and the failing call never
	// returns. This is how the node's guard stops Pebble.
	stopped chan struct{}
	stop    sync.Once
}

func (d *badDisk) MaybeError(op errorfs.Op, _ string) error {
	switch op {
	case errorfs.OpFileWrite, errorfs.OpFileWriteAt, errorfs.OpFileSync, errorfs.OpCreate,
		errorfs.OpFilePreallocate, errorfs.OpReuseForRewrite, errorfs.OpRename:
	default:
		return nil
	}
	left := d.left.Add(-1)
	if left >= 0 || d.once && left < -1 {
		return nil
	}
	if d.stopped != nil {
		d.stop.Do(func() { close(d.stopped) })
		select {}
	}
	return errDisk
}

func (d *badDisk) failed() bool { return d.left.Load() < 0 }

// do runs fn as a node does: a panic or a stopped disk is an error.
func (d *badDisk) do(fn func() error) error {
	done := make(chan error, 1)
	go func() {
		defer func() {
			if p := recover(); p != nil {
				done <- fmt.Errorf("panic: %v", p)
			}
		}()
		done <- fn()
	}()
	select {
	case err := <-done:
		return err
	case <-d.stopped:
		return errDisk
	}
}

// returningLogger lets Pebble go on after a fatal error, so that a commit whose
// write failed returns nil.
type returningLogger struct{ fatal atomic.Int64 }

func (*returningLogger) Infof(string, ...any)    {}
func (*returningLogger) Errorf(string, ...any)   {}
func (l *returningLogger) Fatalf(string, ...any) { l.fatal.Add(1) }

// TestFailedWrites breaks the disk at every write of a run. No marker can say so
// on that disk. After a kill or a power cut, a copy that followed every block it
// was shown, and one that stopped early, are refused or equal to the source.
func TestFailedWrites(t *testing.T) {
	const blocks = 8
	for name, disk := range map[string]func() *badDisk{
		"commit returns nil, disk stays full": func() *badDisk { return &badDisk{} },
		"commit returns nil, one write lost":  func() *badDisk { return &badDisk{once: true} },
		"pebble stops":                        func() *badDisk { return &badDisk{stopped: make(chan struct{})} },
	} {
		t.Run(name, func(t *testing.T) {
			refused, accepted, silent := 0, 0, 0
			for n := int64(0); ; n++ {
				require.Less(t, n, int64(1000))
				d := disk()
				d.left.Store(n)
				inner := vfs.NewStrictMem()
				logger := &returningLogger{}
				opts := &pebble.Options{FS: errorfs.Wrap(inner, d), Logger: logger}
				if d.stopped != nil {
					// Flushes, new logs and the manifest. With a logger that returns,
					// Pebble would retry a failed flush for ever.
					opts.MemTableSize = 4 << 10
				}
				var j *Journal
				failed := d.do(func() error {
					opened, err := Open("/journal", opts)
					if err == nil {
						j = opened
					}
					return err
				})
				src := newChain(t, dbm.NewMemDB(), nil)
				follower, early := newRoot(t, dbm.NewMemDB()), newRoot(t, dbm.NewMemDB())
				for h := range blocks {
					src.journal = j
					if failed != nil {
						src.execute(t)
						src.clear()
						continue
					}
					e := src.next(t)
					before := logger.fatal.Load()
					failed = d.do(func() error { return j.Append(e) })
					if failed != nil {
						continue
					}
					if logger.fatal.Load() > before {
						silent++
					}
					targets := []*rootmulti.Store{follower}
					if h < blocks/2 {
						targets = append(targets, early)
					}
					for _, target := range targets {
						_, err := NewReplayer(j, target, testKeys, types.CommitID{}).CatchUp(context.Background())
						require.NoError(t, err)
					}
				}

				// The old database may still run, so every check gets a copy of the disk.
				kill := vfs.NewStrictMem()
				_, err := vfs.Clone(inner, kill, "/", "/", vfs.CloneSync)
				require.NoError(t, err)
				inner.ResetToSyncedState()
				broken := d.failed()
				for _, state := range []vfs.FS{kill, inner} {
					for _, target := range []*rootmulti.Store{follower, early} {
						fs := vfs.NewMem()
						_, err := vfs.Clone(state, fs, "/", "/")
						require.NoError(t, err)
						if err := accept(fs, src.root.LastCommitID(), types.CommitID{}, target); err != nil {
							refused++
							require.True(t, broken, "refused without a failure: %v", err)
							continue
						}
						accepted++
						require.Equal(t, blocks, int(target.LastCommitID().Version))
						require.Equal(t, dump(src.root), dump(target), "failure at write %d", n)
					}
				}
				if !broken {
					d.left.Store(1 << 40) // closing writes too
					require.NoError(t, j.Close())
					t.Logf("%d failures: %d refused, %d accepted, %d lost writes reported as committed",
						n, refused, accepted, silent)
					break
				}
			}
			require.Positive(t, refused)
			require.Equal(t, disk().stopped == nil, silent > 0)
		})
	}
}
