package flatshadow

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	flatsnapshot "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
)

// releaseHeights bounds the heights that one step releases, four times what a
// publication adds. Indexing and a late cleanup then take turns.
var releaseHeights int64 = 256

// releasePoll is how often a finished index looks for a passed comparison, an
// expired height or a closed reader.
var releasePoll = 10 * time.Second

// Release waits for positive evidence for the same frozen root.
var (
	pendingComparison = prune.PendingComparison
	comparisonPassed  = prune.ComparisonPassed
)

// cleanup deletes the heights of application.db that nothing needs any more:
// those that flat has published, and those that have expired. It runs between
// the publications of the index, on the same goroutine and limiter.
type cleanup struct {
	worker   *historyWorker
	store    *router.Store
	raw      *pebble.DB
	source   *oldDB
	releaser iavlprune.Releaser
	logger   log.Logger

	last int64
	hash []byte

	snapshots *atomic.Pointer[snapshotGate] // nil before this run's first commit

	from      int64 // every height from here up has been released
	cutoff    int64 // every height below has been released
	writable  bool
	withdrawn bool
	started   bool
	linked    bool  // application.db is not a directory itself, so all of it stays
	err       error // the first failure ends the cleanup for this run
}

func (s *historyStore) newCleanup(last int64, limiter *rate.Limiter) (*cleanup, error) {
	info, err := rootmulti.NewStore(s.db.frozen, s.logger).GetCommitInfo(last)
	if err != nil {
		return nil, err
	}
	c := &cleanup{
		worker: s.db.worker,
		store:  s.Store, raw: s.db.raw, source: s.db.worker.source, logger: s.logger,
		releaser: iavlprune.Releaser{DB: s.db.worker.source, Limiter: limiter},
		last:     last, hash: info.Hash(), snapshots: &s.db.worker.snapshots,
		from: s.Store.Newest() + 1, // again, in case a kill interrupted it
	}
	if c.from > last {
		c.from = last + 2 // the predecessor may also have executed last+1
	}
	if err := requireDir(c.source.path()); err != nil {
		c.linked = true
		s.logger.Info("not releasing old IAVL heights", "reason", err)
	}
	return c, nil
}

// allowed reports whether data may go. Without IAVL a damaged flat.db cannot be
// built again from the frozen tree. Keep that tree until a flat snapshot exists.
func (c *cleanup) compared() (bool, error) {
	if c.worker != nil {
		if c.worker.liveDone != nil {
			select {
			case <-c.worker.liveDone:
			default:
				return false, nil
			}
		}
		if c.worker.blocked.Load() {
			return false, nil
		}
	}
	if pending, err := pendingComparison(c.raw); err != nil || pending != 0 {
		return false, err
	}
	if passed, err := comparisonPassed(c.raw, c.last, c.hash); err != nil || !passed {
		return false, err
	}
	return true, nil
}

func (c *cleanup) allowed(ctx context.Context) (bool, error) {
	if ok, err := c.compared(); err != nil || !ok {
		return false, err
	}
	gate := c.snapshots.Load()
	if gate == nil {
		return false, nil
	}
	// A configured public snapshot is still checked. It cannot replace
	// the node's own verified recovery copy, which also carries history.
	if gate.source != nil {
		if ok, err := gate.ready(ctx, c.last+1); err != nil || !ok {
			return false, err
		}
	}
	if c.worker == nil {
		return false, nil
	}
	if err := c.ensureCopy(ctx); err != nil {
		return false, err
	}
	return true, ctx.Err()
}

// snapshotSource is the part of snapshots.Manager that the gate reads.
type snapshotSource interface {
	List() ([]*snapshottypes.Snapshot, error)
	LoadChunk(height uint64, format, chunk uint32) ([]byte, error)
}

// snapshotGate looks for a complete flat snapshot. Only the cleanup uses it
// after it was made.
type snapshotGate struct {
	source  snapshotSource // nil if the node makes no snapshots
	checked map[uint64]bool
}

func newSnapshotGate(manager *snapshots.Manager) *snapshotGate {
	gate := &snapshotGate{checked: map[uint64]bool{}}
	if manager != nil && manager.GetInterval() > 0 {
		gate.source = manager
	}
	return gate
}

// ready reports whether a complete flat snapshot at height from
// or later exists. It asks for the list each time, because old ones are pruned.
func (g *snapshotGate) ready(ctx context.Context, from int64) (bool, error) {
	if g.source == nil {
		return false, nil
	}
	list, err := g.source.List()
	if err != nil {
		return false, err
	}
	for _, s := range list {
		if s.Format != flatsnapshot.Format || s.Height < uint64(from) {
			continue // an IAVL snapshot cannot restore flat
		}
		complete, known := g.checked[s.Height]
		if !known {
			if complete, err = g.complete(ctx, s); err != nil {
				return false, err
			}
			g.checked[s.Height] = complete
		}
		if complete {
			return true, nil
		}
	}
	return false, nil
}

// complete reads every chunk once and checks its hash. A crash can leave the
// snapshot listed without all its chunks, which are not synced. The error is
// only that ctx ended: an unreadable chunk means that the snapshot is no use.
func (g *snapshotGate) complete(ctx context.Context, s *snapshottypes.Snapshot) (bool, error) {
	if s.Chunks == 0 || uint32(len(s.Metadata.ChunkHashes)) != s.Chunks {
		return false, nil
	}
	for i, want := range s.Metadata.ChunkHashes {
		begun := time.Now()
		chunk, err := g.source.LoadChunk(s.Height, s.Format, uint32(i))
		if err != nil || chunk == nil {
			return false, ctx.Err()
		}
		if got := sha256.Sum256(chunk); !bytes.Equal(got[:], want) {
			return false, ctx.Err()
		}
		select { // rest, as the deletes do
		case <-ctx.Done():
		case <-time.After(4 * time.Since(begun)):
		}
		if err := ctx.Err(); err != nil {
			return false, err
		}
	}
	return true, nil
}

// step releases what it can while the index continues down from oldest, which
// is also the height that the index reads next.
func (c *cleanup) step(ctx context.Context, oldest int64) {
	if c.linked || c.err != nil {
		return
	}
	if c.err = c.release(ctx, oldest); c.err != nil && ctx.Err() == nil {
		c.logger.Error("cannot release old IAVL heights, will retry after indexing", "err", c.err)
	}
}

func (c *cleanup) release(ctx context.Context, oldest int64) error {
	if ok, err := c.compared(); err != nil || !ok {
		return err
	}
	// Expired roots are independent of the backup. Keep the import root,
	// the fast index, and the height the backward worker still needs.
	cutoff, err := prune.Cutoff(c.raw)
	if err != nil {
		return err
	}
	if bound := min(cutoff, oldest, c.last); bound > max(c.cutoff, 1) && !c.store.ReadersBelow(bound) {
		if !c.writable {
			if err := c.source.reopenWritable(ctx); err != nil {
				return err
			}
			c.writable = true
		}
		if err := c.releaser.Below(ctx, bound); err != nil {
			return err
		}
		c.cutoff = bound
		c.logger.Info("released expired IAVL heights", "oldest", bound)
	}
	if ok, err := c.allowed(ctx); err != nil || !ok {
		return err
	}
	keep := max(oldest, c.from-releaseHeights)
	if newest := c.store.Newest(); keep < newest {
		snap := c.raw.NewSnapshot()
		err := backfill.VerifyRange(ctx, snap, c.source, c.releaser.Limiter, keep, newest)
		if err = errors.Join(err, snap.Close()); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if !errors.Is(err, backfill.ErrMismatch) {
				return err
			}
			// The frozen reader still covers everything through newest.
			// Stop serving these deltas until a checked publication replaces them.
			c.withdrawn = true
			rollback := c.raw.Set(backfill.OldestKey(), binary.BigEndian.AppendUint64(nil, uint64(newest)), pebble.Sync)
			return errors.Join(fmt.Errorf("check indexed heights before release: %w", err), rollback)
		}
		if err := c.protectRange(ctx, keep, newest); err != nil {
			return fmt.Errorf("verify the recovery range before release: %w", err)
		}
	}
	// With no older range left to serve, finish removes the directory.
	// Still verify each span and drain its readers, but skip per-key deletes.
	whole := oldest <= max(cutoff, 1)
	if keep < c.from {
		drained, err := c.store.Retire(keep)
		if err != nil {
			return err
		}
		if drained {
			if !whole && !c.started {
				if err := c.worker.checkLive(ctx, c.raw); err != nil {
					return err
				}
				c.logger.Info("releasing old IAVL heights", "newest", c.store.Newest(), "indexed", oldest)
				if err := c.source.allowDeletes(ctx); err != nil {
					return err
				}
				c.writable, c.started = true, true
				if err := c.releaser.FastIndex(ctx); err != nil {
					return err
				}
			}
			if !whole {
				if err := c.releaser.Above(ctx, keep, c.from, c.last); err != nil {
					return err
				}
			}
			c.from = keep
			c.logger.Info("retired indexed IAVL heights", "newest", keep)
		}
	}
	return nil
}

// finish runs after the index has stopped. It returns once application.db is
// gone, or at once if that is a link.
func (c *cleanup) finish(ctx context.Context) error {
	if c.linked {
		return nil
	}
	for {
		oldest, _, err := backfill.Oldest(c.raw)
		if err != nil {
			return err
		}
		before := c.from
		c.step(ctx, oldest)
		if c.err != nil {
			return c.err
		}
		// Never skip the readback of remaining spans on the final pass.
		if c.from < before && c.store.Newest() > oldest {
			continue
		}
		if done, err := c.unneeded(ctx, oldest); err != nil {
			return err
		} else if done {
			drained, err := c.store.Retire(0)
			if err != nil {
				return err
			}
			if drained {
				if !c.started {
					if err := c.worker.checkLive(ctx, c.raw); err != nil {
						return err
					}
				}
				if err := c.source.remove(ctx, c.raw); err != nil {
					return err
				}
				c.logger.Info("removed the old application.db", "last_iavl", c.last, "oldest", oldest)
				return nil
			}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(releasePoll):
		}
	}
}

// unneeded reports whether every height that IAVL still has is published on
// flat or has expired.
func (c *cleanup) unneeded(ctx context.Context, oldest int64) (bool, error) {
	if c.worker == nil || !c.worker.repair.verified || c.store.Newest() > oldest {
		return false, nil
	}
	if ok, err := c.allowed(ctx); err != nil || !ok {
		return false, err
	}
	cutoff, err := prune.Cutoff(c.raw)
	if err != nil || oldest <= max(cutoff, 1) {
		return err == nil, err
	}
	// The index stopped above the cutoff, where IAVL had pruned a height. An
	// older one that is left can still be read.
	root, err := iavlprune.OldestRoot(c.source)
	return err == nil && (root == 0 || root >= oldest), err
}

// releasedName is application.db on its way out. Only a directory that holds the
// token recorded in flat.db is ours to delete, whatever else has that name.
const (
	releasedName = "application.db.released"
	tokenName    = "flat-released"
)

func releaseTokenKey() []byte { return flat.MetaKey("iavl/released") }

// requireDir fails unless path itself is a directory. The cleanup never follows
// a link: its target may be shared, or belong to something else.
func requireDir(path string) error {
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		return fmt.Errorf("%s is not a directory itself (%s), so its data is kept", path, info.Mode().Type())
	}
	return err
}

// removeReleased deletes the released database, also after a kill interrupted
// that. It leaves everything it has no proof for and reports whether the
// directory is gone.
func removeReleased(raw *pebble.DB, dataDir string) (gone bool, err error) {
	dir := filepath.Join(dataDir, releasedName)
	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	want, closer, err := raw.Get(releaseTokenKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closer.Close()
	token := filepath.Join(dir, tokenName)
	info, err = os.Lstat(token)
	if errors.Is(err, os.ErrNotExist) || err == nil && !info.Mode().IsRegular() {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	got, err := os.ReadFile(token)
	if err != nil || len(want) != tokenSize || !bytes.Equal(got, want) {
		return false, err
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return false, err
	}
	// The token goes last, so that the next start can continue. RemoveAll
	// deletes a link, not what it points to.
	for _, entry := range entries {
		if entry.Name() == tokenName {
			continue
		}
		if err := os.RemoveAll(filepath.Join(dir, entry.Name())); err != nil {
			return false, err
		}
		atStep("old-entry-removed")
	}
	if err := syncDir(dir); err != nil {
		return false, err
	}
	if err := os.Remove(token); err != nil {
		return false, err
	}
	// A kill here leaves an empty directory, which stays.
	if err := os.Remove(dir); err != nil {
		return false, err
	}
	return true, syncDir(dataDir)
}

const tokenSize = 32

// markReleased records in flat.db, and then in dir, that dir may be deleted.
func markReleased(raw *pebble.DB, dir string) error {
	token := make([]byte, tokenSize)
	if _, err := rand.Read(token); err != nil {
		return err
	}
	if err := raw.Set(releaseTokenKey(), token, pebble.Sync); err != nil {
		return err
	}
	atStep("release-recorded")
	path := filepath.Join(dir, tokenName)
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err // left by an interrupted call
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(token)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDir(dir)
}

// deletesKey is in application.db before deleting live dependencies. The last IAVL
// height is then no longer a source to build flat.db from.
const deletesKey = "flat/released"

var errOldClosed = errors.New("the old application.db is closed")

// oldDB is application.db after the switch. It is read-only until the cleanup
// may start, and readers continue when that reopens it.
type oldDB struct {
	dataDir string

	mu        sync.RWMutex
	db        dbm.DB // nil once closed
	iterators sync.Map
}

var _ dbm.DB = (*oldDB)(nil)

// swap calls change once no iterator is open. It does not hold the lock while
// it waits, because the owner of an iterator may need another read to finish.
func (o *oldDB) swap(ctx context.Context, change func() error) error {
	for {
		o.mu.Lock()
		open := false
		o.iterators.Range(func(any, any) bool { open = true; return false })
		if !open {
			defer o.mu.Unlock()
			return change()
		}
		o.mu.Unlock()
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func (o *oldDB) allowDeletes(ctx context.Context) error {
	if err := o.reopenWritable(ctx); err != nil {
		return err
	}
	return o.SetSync([]byte(deletesKey), []byte{1})
}

func (o *oldDB) reopenWritable(ctx context.Context) error {
	if err := requireDir(o.path()); err != nil {
		return err
	}
	return o.swap(ctx, func() error {
		if o.db == nil {
			return errOldClosed
		}
		err := o.db.Close()
		o.db = nil
		if err != nil {
			return err
		}
		db, err := openOld(o.dataDir, false)
		if err != nil {
			readOnly, again := openOld(o.dataDir, true)
			if again == nil {
				o.db = readOnly
			}
			return errors.Join(err, again)
		}
		o.db = db
		return nil
	})
}

func (o *oldDB) path() string { return filepath.Join(o.dataDir, "application.db") }

// remove deletes the database after its last use. raw is flat.db. The rename
// decides: before it the next start opens the whole database, after it none.
func (o *oldDB) remove(ctx context.Context, raw *pebble.DB) error {
	dst := filepath.Join(o.dataDir, releasedName)
	err := o.swap(ctx, func() error {
		if o.db == nil {
			return errOldClosed
		}
		if err := requireDir(o.path()); err != nil {
			return err
		}
		// A rename would replace an empty directory.
		if _, err := os.Lstat(dst); err == nil {
			return fmt.Errorf("%s already exists; move it away and restart the node to remove the old application.db", dst)
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		err := o.db.Close()
		o.db = nil
		if err != nil {
			return err
		}
		if err := markReleased(raw, o.path()); err != nil {
			return err
		}
		atStep("release-marked")
		if err := os.Rename(o.path(), dst); err != nil {
			return err
		}
		return syncDir(o.dataDir)
	})
	if err != nil {
		return err
	}
	atStep("old-renamed")
	if gone, err := removeReleased(raw, o.dataDir); err != nil {
		return err
	} else if !gone {
		return fmt.Errorf("%s changed while it was being removed, so the rest is kept", dst)
	}
	return nil
}

func (o *oldDB) Close() error {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.db == nil {
		return nil
	}
	db := o.db
	o.db = nil
	return db.Close()
}

// use calls f with the open database, which stays open meanwhile.
func use[T any](o *oldDB, f func(dbm.DB) (T, error)) (T, error) {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.db == nil {
		var none T
		return none, errOldClosed
	}
	return f(o.db)
}

func (o *oldDB) do(f func(dbm.DB) error) error {
	_, err := use(o, func(db dbm.DB) (struct{}, error) { return struct{}{}, f(db) })
	return err
}

func (o *oldDB) Get(key []byte) ([]byte, error) {
	return use(o, func(db dbm.DB) ([]byte, error) { return db.Get(key) })
}

func (o *oldDB) Has(key []byte) (bool, error) {
	return use(o, func(db dbm.DB) (bool, error) { return db.Has(key) })
}

func (o *oldDB) Set(key, value []byte) error {
	return o.do(func(db dbm.DB) error { return db.Set(key, value) })
}

func (o *oldDB) SetSync(key, value []byte) error {
	return o.do(func(db dbm.DB) error { return db.SetSync(key, value) })
}

func (o *oldDB) Delete(key []byte) error {
	return o.do(func(db dbm.DB) error { return db.Delete(key) })
}

func (o *oldDB) DeleteSync(key []byte) error {
	return o.do(func(db dbm.DB) error { return db.DeleteSync(key) })
}

func (o *oldDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	return use(o, func(db dbm.DB) (dbm.Iterator, error) { return o.track(db.Iterator(start, end)) })
}

func (o *oldDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	return use(o, func(db dbm.DB) (dbm.Iterator, error) { return o.track(db.ReverseIterator(start, end)) })
}

func (o *oldDB) track(it dbm.Iterator, err error) (dbm.Iterator, error) {
	if err != nil {
		return nil, err
	}
	tracked := &oldIterator{Iterator: it, open: &o.iterators}
	o.iterators.Store(tracked, nil)
	return tracked, nil
}

type oldIterator struct {
	dbm.Iterator
	open *sync.Map
}

func (it *oldIterator) Close() error {
	defer it.open.Delete(it)
	return it.Iterator.Close()
}

// NewBatch is for the cleanup, which alone writes and alone reopens. Like the
// engines it cannot report an error, so do not call it on a closed database.
func (o *oldDB) NewBatch() dbm.Batch {
	o.mu.RLock()
	defer o.mu.RUnlock()
	if o.db == nil {
		panic(errOldClosed)
	}
	return o.db.NewBatch()
}

func (o *oldDB) Print() error { return o.do(func(db dbm.DB) error { return db.Print() }) }

func (o *oldDB) Stats() map[string]string {
	stats, _ := use(o, func(db dbm.DB) (map[string]string, error) { return db.Stats(), nil })
	return stats
}

func (o *oldDB) Compact(start, end []byte) error {
	return o.do(func(db dbm.DB) error { return db.Compact(start, end) })
}
