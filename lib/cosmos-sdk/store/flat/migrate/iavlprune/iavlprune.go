// Package iavlprune deletes heights that nothing needs any more from a stopped
// IAVL application.db, while other heights are still read from it.
//
// IAVL trees share nodes. A tree at height H only contains nodes that a height
// up to H wrote, so once every height above K is released, the nodes written
// above K can go. At the old end, IAVL's orphan records name the last height
// that needs each node, as for IAVL's own pruning.
//
// The caller must have stopped all reads of the released heights. A killed call
// can be repeated: a parent is deleted after its children, and a root last.
package iavlprune

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
)

var batchKeys = 1000 // tests lower it

const (
	// restFactor makes a pass rest this many times as long as each batch took,
	// as the flat pruner does, so that block commits get the disk.
	restFactor = 4
	hashSize   = 32
)

// Releaser deletes from DB. Limiter, if set, is charged one token per tree node
// that is read.
type Releaser struct {
	DB          dbm.DB
	Limiter     *rate.Limiter
	BeforeWrite func() error // optional space check before writing tombstones
}

// Above deletes the heights above keep. from is the previous keep
// height, or an upper bound on the first pass. Preserve the commit info of
// last because it identifies the database.
func (r Releaser) Above(ctx context.Context, keep, from, last int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	d := r.deleter(ctx)
	names, err := storeNames(r.DB)
	if err != nil {
		return err
	}
	for _, store := range names {
		if err := d.above(store, keep); err != nil {
			return errors.Join(fmt.Errorf("release store %q above height %d: %w", store, keep, err), d.close())
		}
	}
	for h := keep + 1; h <= min(from, last+1); h++ {
		if h == last {
			continue
		}
		if err := d.delete(commitInfoKey(h)); err != nil {
			return errors.Join(err, d.close())
		}
	}
	return errors.Join(d.flush(), d.close())
}

// Between releases only the open interval (keep, last). The last tree
// remains a repair source. An orphan records the inclusive lifetime of a
// replaced node. Nodes with no record, or shared across either end, stay.
func (r Releaser) Between(ctx context.Context, keep, last int64) error {
	if keep < 1 || last <= keep {
		return fmt.Errorf("invalid IAVL release interval (%d, %d)", keep, last)
	}
	names, err := storeNames(r.DB)
	if err != nil {
		return err
	}
	// A restart may have recorded retirement before deleting the first root.
	newest, err := NewestRoot(r.DB, last-1)
	if err != nil {
		return err
	}
	d := r.deleter(ctx)
	for h := newest; h > keep; h-- {
		if err := d.delete(commitInfoKey(h)); err != nil {
			return errors.Join(err, d.close())
		}
	}
	for _, store := range names {
		if err := d.scan(rootKey(store, keep+1), rootKey(store, last), d.delete); err != nil {
			return errors.Join(err, d.close())
		}
		if err := d.orphans(store, keep, last); err != nil {
			return errors.Join(err, d.close())
		}
	}
	return errors.Join(d.flush(), d.close())
}

// Below deletes the heights below cutoff. It leaves commit infos below the
// oldest root, which IAVL's own pruning left behind too.
func (r Releaser) Below(ctx context.Context, cutoff int64) error {
	oldest, err := OldestRoot(r.DB)
	if err != nil || oldest == 0 {
		return err
	}
	_, err = r.below(ctx, oldest, cutoff, nil)
	return err
}

// Expiry tracks commit infos and scans for one stopped database. After a
// restart, the oldest remaining root gives a safe place to repeat from.
type Expiry struct {
	next   int64
	stores []string
	resume map[string][]byte // first possible remaining key per scan
}

// Step writes at most one batch below cutoff. It returns true once no
// expired roots or orphans remain. The caller may raise cutoff between calls.
func (e *Expiry) Step(ctx context.Context, r Releaser, cutoff int64) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	start := e.next
	if start == 0 {
		oldest, err := OldestRoot(r.DB)
		if err != nil || oldest == 0 {
			return err == nil, err
		}
		start = oldest
		// Across a gap the same root can cover many batches. After a restart,
		// skip the commit infos already removed instead of rewriting tombstones.
		for start < cutoff {
			if err := ctx.Err(); err != nil {
				return false, err
			}
			exists, err := r.DB.Has(commitInfoKey(start))
			if err != nil {
				return false, err
			}
			if exists {
				break
			}
			start++
		}
	}
	if e.stores == nil {
		names, err := storeNames(r.DB)
		if err != nil {
			return false, err
		}
		e.stores = names
		e.resume = make(map[string][]byte)
	}
	next, err := r.below(ctx, start, cutoff, e)
	if err != nil {
		// A failed batch may still contain the keys the scan passed.
		*e = Expiry{}
		return false, err
	}
	e.next = next
	return next == 0, nil
}

// A nonzero result is the next commit info to delete.
func (r Releaser) below(ctx context.Context, start, cutoff int64, expiry *Expiry) (int64, error) {
	end := cutoff
	roots := cutoff
	// Reserve at least half the batch for roots and orphan pairs.
	if expiry != nil && cutoff-start > int64(batchKeys/2) {
		end = start + int64(batchKeys/2)
		// Keep a root at or before the first unprocessed commit info. Across a
		// gap, deleting it could make a restart skip the rest of the gap.
		var err error
		roots, err = NewestRoot(r.DB, end)
		if err != nil {
			return 0, err
		}
	}
	d := r.deleter(ctx)
	d.expiry = expiry
	for h := start; h < end; h++ {
		if err := d.delete(commitInfoKey(h)); err != nil {
			return 0, errors.Join(err, d.close())
		}
	}
	var names []string
	var err error
	if expiry != nil {
		names = expiry.stores
	} else {
		names, err = storeNames(r.DB)
		if err != nil {
			return 0, errors.Join(err, d.close())
		}
	}
	// Keep a low root until the last orphan batch. If the cutoff rises
	// after a restart, that root still identifies the gap to finish.
	err = d.below(names, roots)
	if err != nil && !errors.Is(err, errBatchFull) {
		return 0, errors.Join(err, d.close())
	}
	if err == nil && end == cutoff {
		end = 0
	}
	return end, errors.Join(d.flush(), d.close())
}

// FastIndex deletes IAVL's index of the latest values. Reads at a height do not
// use it.
func (r Releaser) FastIndex(ctx context.Context) error {
	names, err := storeNames(r.DB)
	if err != nil {
		return err
	}
	d := r.deleter(ctx)
	for _, store := range names {
		if err := d.scan(prefix(store, 'f'), prefix(store, 'g'), d.delete); err != nil {
			return errors.Join(err, d.close())
		}
	}
	return errors.Join(d.flush(), d.close())
}

// NewestRoot returns the newest height up to atMost that any store has a tree
// for, or 0.
func NewestRoot(db dbm.DB, atMost int64) (int64, error) {
	names, err := storeNames(db)
	if err != nil {
		return 0, err
	}
	var newest int64
	for _, store := range names {
		versions, err := rootsBelow(db, store, atMost+1, 1)
		if err != nil {
			return 0, err
		}
		if len(versions) > 0 {
			newest = max(newest, versions[0])
		}
	}
	return newest, nil
}

// OldestRoot returns the oldest height that any store has a tree for, or 0.
func OldestRoot(db dbm.DB) (int64, error) {
	names, err := storeNames(db)
	if err != nil {
		return 0, err
	}
	var oldest int64
	for _, store := range names {
		keys, err := keysIn(db, prefix(store, 'r'), prefix(store, 's'), 1)
		if err != nil {
			return 0, err
		}
		if len(keys) == 0 {
			continue
		}
		version, err := rootVersion(store, keys[0])
		if err != nil {
			return 0, err
		}
		if oldest == 0 || version < oldest {
			oldest = version
		}
	}
	return oldest, nil
}

var errBatchFull = errors.New("IAVL deletion batch full")

type deleter struct {
	Releaser
	expiry *Expiry // stop at the first full batch
	ctx    context.Context
	batch  dbm.Batch
	keys   int
	begun  time.Time
}

func (r Releaser) deleter(ctx context.Context) *deleter {
	return &deleter{Releaser: r, ctx: ctx, batch: r.DB.NewBatch(), begun: time.Now()}
}

func (d *deleter) delete(key []byte) error {
	// Stop only when another delete is needed. The last root may fit
	// exactly at the end of the final batch.
	if d.expiry != nil && d.keys == batchKeys {
		return errBatchFull
	}
	if err := d.batch.Delete(key); err != nil {
		return err
	}
	if d.keys++; d.keys < batchKeys || d.expiry != nil {
		return nil
	}
	return d.flush()
}

// flush need not sync. A crash loses the latest batches, and the next call
// deletes them again.
func (d *deleter) flush() error {
	if d.keys == 0 {
		return d.ctx.Err()
	}
	if d.BeforeWrite != nil {
		if err := d.BeforeWrite(); err != nil {
			return err
		}
	}
	if err := errors.Join(d.batch.Write(), d.batch.Close()); err != nil {
		return err
	}
	d.batch, d.keys = d.DB.NewBatch(), 0
	select {
	case <-d.ctx.Done():
		return d.ctx.Err()
	case <-time.After(restFactor * time.Since(d.begun)):
	}
	d.begun = time.Now()
	return nil
}

func (d *deleter) close() error { return d.batch.Close() }

func (d *deleter) above(store string, keep int64) error {
	end := int64(-1) // every version
	for {
		versions, err := rootsBelow(d.DB, store, end, batchKeys)
		if err != nil {
			return err
		}
		for i, version := range versions {
			if version <= keep {
				return nil
			}
			var older int64
			if i+1 < len(versions) {
				older = versions[i+1]
			} else if next, err := rootsBelow(d.DB, store, version, 1); err != nil {
				return err
			} else if len(next) > 0 {
				older = next[0]
			}
			if err := d.tree(store, version, older); err != nil {
				return err
			}
			end = version
		}
		if len(versions) == 0 {
			return nil
		}
	}
}

// tree deletes the root at version and the nodes written after older, the next
// height that still has a tree.
func (d *deleter) tree(store string, version, older int64) error {
	key := rootKey(store, version)
	root, err := d.DB.Get(key)
	if err != nil {
		return err
	}
	if len(root) > 0 { // else the store was empty
		if err := d.nodes(store, root, older); err != nil {
			return err
		}
	}
	return d.delete(key)
}

func (d *deleter) nodes(store string, hash []byte, older int64) error {
	if d.Limiter != nil {
		waiting := time.Now()
		if err := d.Limiter.Wait(d.ctx); err != nil {
			return err
		}
		// Waiting already gives the disk a rest. Charge only active work.
		d.begun = d.begun.Add(time.Since(waiting))
	}
	key := append(prefix(store, 'n'), hash...)
	raw, err := d.DB.Get(key)
	if err != nil || raw == nil { // an interrupted call deleted it and all below
		return err
	}
	node, err := iavlnode.Decode(raw, hash)
	if err != nil {
		return err
	}
	if node.Version <= older {
		return nil
	}
	if node.Height > 0 {
		if err := errors.Join(d.nodes(store, node.Left, older), d.nodes(store, node.Right, older)); err != nil {
			return err
		}
	}
	return d.delete(key)
}

func (d *deleter) below(stores []string, cutoff int64) error {
	for _, store := range stores {
		if err := d.orphans(store, 0, cutoff); err != nil {
			return fmt.Errorf("release store %q below height %d: %w", store, cutoff, err)
		}
	}
	for _, store := range stores {
		if err := d.scan(prefix(store, 'r'), rootKey(store, cutoff), d.delete); err != nil {
			return fmt.Errorf("release store %q below height %d: %w", store, cutoff, err)
		}
	}
	return nil
}

func (d *deleter) orphans(store string, keep, cutoff int64) error {
	// o<last height that needs the node><first height><hash>
	p := prefix(store, 'o')
	start := binary.BigEndian.AppendUint64(p, uint64(keep+1))
	end := binary.BigEndian.AppendUint64(prefix(store, 'o'), uint64(cutoff))
	return d.scan(start, end, func(key []byte) error {
		if len(key) != len(p)+16+hashSize {
			return fmt.Errorf("%w: IAVL orphan %X", flat.ErrCorrupt, key)
		}
		first := binary.BigEndian.Uint64(key[len(p)+8:])
		if first == 0 || first > binary.BigEndian.Uint64(key[len(p):]) {
			return fmt.Errorf("%w: IAVL orphan lifetime %X", flat.ErrCorrupt, key)
		}
		if first <= uint64(keep) {
			return d.ctx.Err()
		}
		// Written before its record, so an interrupted call finds it again.
		if err := d.delete(append(prefix(store, 'n'), key[len(key)-hashSize:]...)); err != nil {
			return err
		}
		return d.delete(key)
	})
}

// scan calls each for the keys in [start, end). No iterator stays open while it
// deletes, because an open one keeps the space in use.
func (d *deleter) scan(start, end []byte, each func(key []byte) error) error {
	prefix := start
	if d.expiry != nil {
		if key := d.expiry.resume[string(prefix)]; key != nil {
			start = key
		}
	}
	for {
		keys, err := keysIn(d.DB, start, end, batchKeys)
		if err != nil {
			return err
		}
		for _, key := range keys {
			if err := each(key); err != nil {
				if err == errBatchFull {
					// Seek inclusively. The batch may have deleted the node but not its orphan record.
					d.expiry.resume[string(prefix)] = key
				}
				return err
			}
		}
		if len(keys) < batchKeys {
			return d.ctx.Err()
		}
		start = append(bytes.Clone(keys[len(keys)-1]), 0)
	}
}

func keysIn(db dbm.DB, start, end []byte, limit int) (keys [][]byte, err error) {
	if bytes.Compare(start, end) >= 0 {
		return nil, nil
	}
	it, err := db.Iterator(start, end)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ; it.Valid() && len(keys) < limit; it.Next() {
		keys = append(keys, bytes.Clone(it.Key()))
	}
	return keys, it.Error()
}

// rootsBelow returns up to limit versions below end, newest first. A negative
// end means no bound.
func rootsBelow(db dbm.DB, store string, end int64, limit int) (versions []int64, err error) {
	bound := prefix(store, 's')
	if end >= 0 {
		bound = rootKey(store, end)
	}
	it, err := db.ReverseIterator(prefix(store, 'r'), bound)
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	for ; it.Valid() && len(versions) < limit; it.Next() {
		version, err := rootVersion(store, it.Key())
		if err != nil {
			return nil, err
		}
		versions = append(versions, version)
	}
	return versions, it.Error()
}

func rootVersion(store string, key []byte) (int64, error) {
	bz := key[len(prefix(store, 'r')):]
	if len(bz) != 8 {
		return 0, fmt.Errorf("%w: IAVL root %X", flat.ErrCorrupt, key)
	}
	return int64(binary.BigEndian.Uint64(bz)), nil
}

const storePrefix = "s/k:"

func prefix(store string, kind byte) []byte { return append([]byte(storePrefix+store+"/"), kind) }

func rootKey(store string, version int64) []byte {
	return binary.BigEndian.AppendUint64(prefix(store, 'r'), uint64(version))
}

func commitInfoKey(height int64) []byte { return fmt.Appendf(nil, "s/%d", height) }

// storeNames lists the stores that have any record, also those that the app no
// longer mounts.
func storeNames(db dbm.DB) (names []string, err error) {
	start, end := []byte(storePrefix), []byte("s/k;")
	for {
		keys, err := keysIn(db, start, end, 1)
		if err != nil || len(keys) == 0 {
			return names, err
		}
		name, _, ok := bytes.Cut(keys[0][len(storePrefix):], []byte("/"))
		if !ok {
			return nil, fmt.Errorf("%w: IAVL key %X", flat.ErrCorrupt, keys[0])
		}
		names = append(names, string(name))
		start = []byte(storePrefix + string(name) + "0") // '0' follows '/'
	}
}
