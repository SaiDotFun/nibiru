package live

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"sync"

	"github.com/cockroachdb/pebble"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ErrSourceDamage means a second read confirmed a damaged commit or
// tree, including the authenticated index fallback where available.
var ErrSourceDamage = errors.New("unrecoverable frozen IAVL node")

// ErrCopyCorrupt distinguishes damaged flat tables from an unreadable
// source or a temporary I/O error. Only the former can justify rebuilding.
var ErrCopyCorrupt = errors.New("damaged flat record during comparison")

type copyDamage struct {
	store string
	err   error
}

func (d *copyDamage) Error() string {
	return fmt.Sprintf("%v in %q: %v", ErrCopyCorrupt, d.store, d.err)
}
func (d *copyDamage) Unwrap() error        { return d.err }
func (d *copyDamage) Is(target error) bool { return target == ErrCopyCorrupt }

// SameDamage ignores physical filenames, which compaction can change.
func SameDamage(first, second error) bool {
	var a, b *copyDamage
	return errors.As(first, &a) && errors.As(second, &b) && a.store == b.store && pebble.IsCorruptionError(a.err) == pebble.IsCorruptionError(b.err)
}

func copyRead(store string, err error) error {
	if err != nil && (pebble.IsCorruptionError(err) || errors.Is(err, flat.ErrCorrupt)) {
		return &copyDamage{store, err}
	}
	return err
}

// Audit reads the records themselves on both sides. The caller pins height
// against pruning. Each store gets its own short-lived flat snapshot.
func Audit(ctx context.Context, src Source, db *pebble.DB, height int64) ([]byte, map[string]int64, error) {
	return AuditWithRetry(ctx, src, db, height, nil)
}

// AuditStatus reports the result of checking a store.
type AuditStatus uint8

const (
	Suspect AuditStatus = iota
	Resolved
	SourceDamaged
)

// AuditWithRetry reports a suspect store before attempting confirmation.
// A successful check of that same store resolves the suspicion. The callback
// is serial and does not decide what counts as damage. An empty store
// reports the result of reading the import and commit metadata.
func AuditWithRetry(ctx context.Context, src Source, db *pebble.DB, height int64, retry func(store string, status AuditStatus)) ([]byte, map[string]int64, error) {
	raw, closer, err := db.Get(multi.SourceKey())
	if err != nil {
		return nil, nil, copyRead("import/source", err)
	}
	var info types.CommitInfo
	if err := errors.Join(info.Unmarshal(raw), closer.Close()); err != nil {
		return nil, nil, err
	}
	if info.Version != height {
		return nil, nil, fmt.Errorf("import height %d, expected %d", info.Version, height)
	}
	return auditAt(ctx, src, db, info.CommitID(), 1, nil, retry)
}

func auditRoots(src Source, expected types.CommitID) (map[string][]byte, error) {
	frozen, err := src.Get(fmt.Appendf(nil, "s/%d", expected.Version))
	if err != nil {
		return nil, err
	}
	var original types.CommitInfo
	if err := original.Unmarshal(frozen); err != nil {
		return nil, fmt.Errorf("%w: invalid frozen commit: %w", flat.ErrCorrupt, err)
	}
	if original.Version != expected.Version || !bytes.Equal(expected.Hash, original.Hash()) {
		return nil, fmt.Errorf("%w: unconfirmed IAVL root at %d", flat.ErrCorrupt, expected.Version)
	}
	return storeHashes(frozen, expected.Version)
}

// AuditAt also works before handoff, when a staged copy still records the
// height at which it originally started following IAVL.
func AuditAt(ctx context.Context, src Source, db *pebble.DB, expected types.CommitID, workers int, progress func(string, int64)) ([]byte, map[string]int64, error) {
	return auditAt(ctx, src, db, expected, workers, progress, nil)
}

func auditAt(ctx context.Context, src Source, db *pebble.DB, expected types.CommitID, workers int, progress func(string, int64), retry func(string, AuditStatus)) ([]byte, map[string]int64, error) {
	height := expected.Version
	roots, err := auditRoots(src, expected)
	if err != nil && (errors.Is(err, flat.ErrCorrupt) || IsSourceCorruption(err)) {
		first := err
		roots, err = auditRoots(src, expected)
		if err != nil && err.Error() == first.Error() && (errors.Is(err, flat.ErrCorrupt) || IsSourceCorruption(err)) {
			return nil, nil, fmt.Errorf("%w at %d: %w", ErrSourceDamage, height, err)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	hashes, err := copiedHashes(db, height)
	if err != nil {
		return nil, nil, copyRead("commit info", err)
	}
	if retry != nil {
		retry("", Resolved)
	}
	names := maps.Clone(roots)
	maps.Copy(names, hashes)
	counts := make(map[string]int64, len(names))
	var mu sync.Mutex
	var unavailable []error
	group, scan := errgroup.WithContext(ctx)
	group.SetLimit(max(workers, 1))
	for _, name := range slices.Sorted(maps.Keys(names)) {
		group.Go(func() error {
			ctx := scan
			if err := ctx.Err(); err != nil {
				return err
			}
			check := func(sums map[string][]byte, fallback bool) (int64, *StoreDifference, error) {
				root, sourceOK := roots[name]
				sum, copyOK := sums[name]
				if !sourceOK || !copyOK {
					return 0, &StoreDifference{Store: name, Reason: "store list differs"}, nil
				}
				tree, err := openTree(src, name, height, root)
				if err != nil {
					return 0, nil, err
				}
				view, err := history.NewReader(db, height)
				if err != nil {
					return 0, nil, flatRead(name, nil, err)
				}
				var count int64
				var summary lthash.Summary
				keys, err := differentKeys(ctx, tree, view, name, 1, fallback, func(key, value []byte) {
					summary.Add(name, key, value)
					count++
				})
				if err = errors.Join(err, view.Close()); err != nil {
					return 0, nil, err
				}
				if len(keys) > 0 {
					return 0, &StoreDifference{Store: name, Reason: "the records differ", Keys: keys}, nil
				}
				got := summary.Checksum()
				if !bytes.Equal(got[:], sum) {
					return 0, &StoreDifference{Store: name, Reason: "the summary differs"}, nil
				}
				return count, nil, nil
			}
			n, d, err := check(hashes, false)
			if retry != nil && ctx.Err() == nil && (errors.Is(err, errBadNode) || errors.Is(err, ErrCopyCorrupt) || d != nil) {
				retry(name, Suspect)
			}
			// If the tree has an unreadable leaf, accept an alternate copy
			// only if it proves the exact hash committed by the parent.
			fallback := errors.Is(err, errBadNode)
			if fallback {
				first := err
				n, d, err = check(hashes, true)
				// The index can recover the first missing leaf and expose a
				// different damaged node. Confirm that node with the same walk.
				if errors.Is(err, errBadNode) && err.Error() != first.Error() {
					first = err
					n, d, err = check(hashes, true)
				}
				if errors.Is(err, errBadNode) && err.Error() == first.Error() {
					// Keep checking the remaining stores. Any difference there
					// takes precedence over an incomplete source.
					mu.Lock()
					if retry != nil {
						retry(name, SourceDamaged)
					}
					unavailable = append(unavailable, fmt.Errorf("%s: %w", name, err))
					mu.Unlock()
					return nil
				}
			}
			if err != nil {
				return err
			}
			if d != nil {
				// Reopen both sides and require exactly the same evidence twice.
				again, err := copiedHashes(db, height)
				if err != nil {
					return err
				}
				_, confirmed, err := check(again, fallback)
				if err != nil {
					return err
				}
				if !reflect.DeepEqual(d, confirmed) || !bytes.Equal(hashes[name], again[name]) {
					return fmt.Errorf("inconsistent reads of %q at %d", name, height)
				}
				return &Difference{Height: height, Stores: []StoreDifference{*d}}
			}
			mu.Lock()
			counts[name] = n
			if retry != nil && len(unavailable) == 0 {
				retry(name, Resolved)
			}
			if progress != nil {
				progress(name, n)
			}
			mu.Unlock()
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, nil, err
	}
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	if len(unavailable) > 0 {
		return expected.Hash, counts, fmt.Errorf("%w at %d, compared %v, unavailable %w", ErrSourceDamage, height, counts, errors.Join(unavailable...))
	}
	return expected.Hash, counts, nil
}
