package live

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"maps"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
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
	return auditImport(ctx, src, db, height, retry, nil)
}

// ResumeAudit continues the pending background comparison. Independent
// checks and damage confirmation always use AuditWithRetry or AuditAt.
// The caller owns the cursor. Run only one audit at a time and wait for
// it to return, even after cancellation, before clearing or replacing the
// comparison, rolling back the store, or closing the database.
func ResumeAudit(ctx context.Context, src Source, db *pebble.DB, height int64, retry func(string, AuditStatus), logger log.Logger) ([]byte, map[string]int64, error) {
	return auditImport(ctx, src, db, height, retry, &auditProgress{db: db, logger: logger, lastSave: time.Now()})
}

func auditImport(ctx context.Context, src Source, db *pebble.DB, height int64, retry func(string, AuditStatus), run *auditProgress) ([]byte, map[string]int64, error) {
	raw, closer, err := db.Get(multi.SourceKey())
	if err != nil {
		return nil, nil, run.copyError("import/source", err)
	}
	var info types.CommitInfo
	if err := errors.Join(info.Unmarshal(raw), closer.Close()); err != nil {
		return nil, nil, err
	}
	if info.Version != height {
		return nil, nil, fmt.Errorf("import height %d, expected %d", info.Version, height)
	}
	return auditAt(ctx, src, db, info.CommitID(), 1, nil, retry, run)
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
	return auditAt(ctx, src, db, expected, workers, progress, nil, nil)
}

func auditAt(ctx context.Context, src Source, db *pebble.DB, expected types.CommitID, workers int, progress func(string, int64), retry func(string, AuditStatus), run *auditProgress) ([]byte, map[string]int64, error) {
	height := expected.Version
	roots, err := auditRoots(src, expected)
	if err != nil && (errors.Is(err, flat.ErrCorrupt) || IsSourceCorruption(err)) {
		if clearErr := run.discard(); clearErr != nil {
			return nil, nil, clearErr
		}
		first := err
		roots, err = auditRoots(src, expected)
		if err != nil && err.Error() == first.Error() && (errors.Is(err, flat.ErrCorrupt) || IsSourceCorruption(err)) {
			return nil, nil, fmt.Errorf("%w at %d: %w", ErrSourceDamage, height, err)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	hashes, copyHash, err := copiedHashes(db, height)
	if err != nil {
		return nil, nil, run.copyError("commit info", err)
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
	ordered := slices.Sorted(maps.Keys(names))
	var saved *auditPosition
	if run != nil && !run.discarded {
		// A changed store list must go through normal difference confirmation.
		if len(roots) == len(names) && len(hashes) == len(names) {
			saved = loadPosition(db, expected, copyHash, ordered)
		}
		if saved != nil {
			valid, err := saved.checkCounts(src, roots)
			if err != nil && !errors.Is(err, errBadNode) {
				return nil, nil, err
			}
			if !valid {
				if err := run.discard(); err != nil {
					return nil, nil, err
				}
				saved = nil
			} else {
				maps.Copy(counts, saved.Finished)
				ordered = ordered[len(counts):]
			}
		}
		defer func() {
			if ctx.Err() != nil && run.current != nil {
				run.save()
			}
		}()
	}
	for _, name := range ordered {
		group.Go(func() error {
			ctx := scan
			if err := ctx.Err(); err != nil {
				return err
			}
			var resume *auditPosition
			if saved != nil && saved.Store == name {
				resume = saved
			}
			check := func(sums map[string][]byte, fallback bool, start *auditPosition) (int64, *StoreDifference, error) {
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
				a := &storeAudit{}
				a.Store = name
				if run != nil && !run.discarded {
					a.run = run
					if start != nil {
						a.auditPosition = *start
					} else {
						a.Format = 2
						a.CopyHash = copyHash
						a.Height = height
						a.Hash = expected.Hash
						a.Finished = maps.Clone(counts)
					}
					run.current = a
				}
				keys, err := differentKeys(ctx, tree, view, name, 1, fallback, a)
				if err = errors.Join(err, view.Close()); err != nil {
					return 0, nil, err
				}
				if len(keys) > 0 {
					return 0, &StoreDifference{Store: name, Reason: "the records differ", Keys: keys}, nil
				}
				got := a.Summary.Checksum()
				if !bytes.Equal(got[:], sum) || start != nil && a.Count != a.total {
					return 0, &StoreDifference{Store: name, Reason: "the summary differs"}, nil
				}
				return a.Count, nil, nil
			}
			n, d, err := check(hashes, false, resume)
			if errors.Is(err, errBadNode) || errors.Is(err, ErrCopyCorrupt) || d != nil {
				if clearErr := run.discard(); clearErr != nil {
					return clearErr
				}
				if retry != nil && ctx.Err() == nil {
					retry(name, Suspect)
				}
			}
			// If the tree has an unreadable leaf, accept an alternate copy
			// only if it proves the exact hash committed by the parent.
			fallback := errors.Is(err, errBadNode)
			if fallback {
				first := err
				n, d, err = check(hashes, true, nil)
				// The index can recover the first missing leaf and expose a
				// different damaged node. Confirm that node with the same walk.
				if errors.Is(err, errBadNode) && err.Error() != first.Error() {
					first = err
					n, d, err = check(hashes, true, nil)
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
				again, _, err := copiedHashes(db, height)
				if err != nil {
					return err
				}
				full, confirmed, err := check(again, fallback, nil)
				if err != nil {
					return err
				}
				if resume != nil && !fallback && confirmed == nil {
					// Only the saved prefix disagreed. The full store passed.
					n = full
				} else if !reflect.DeepEqual(d, confirmed) || !bytes.Equal(hashes[name], again[name]) {
					return fmt.Errorf("inconsistent reads of %q at %d", name, height)
				} else {
					return &Difference{Height: height, Stores: []StoreDifference{*d}}
				}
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

// Next is the inclusive lower bound for both readers. Finished contains
// exactly the stores preceding Store in sorted order.
type auditPosition struct {
	Format   int
	Height   int64
	Hash     []byte
	CopyHash []byte // digest of the flat commit record at Height
	Store    string
	Next     []byte
	Count    int64
	Summary  lthash.Summary
	Finished map[string]int64
}

func loadPosition(db *pebble.DB, id types.CommitID, copyHash []byte, names []string) *auditPosition {
	raw, closer, err := db.Get(prune.AuditCursorKey())
	if err != nil {
		return nil
	}
	defer closer.Close()
	var p auditPosition
	if len(raw) < 4 || binary.BigEndian.Uint32(raw) != crc32.ChecksumIEEE(raw[4:]) {
		return nil
	}
	if json.Unmarshal(raw[4:], &p) != nil || p.Format != 2 || !bytes.Equal(p.CopyHash, copyHash) || p.Height != id.Version || !bytes.Equal(p.Hash, id.Hash) {
		return nil
	}
	if len(p.Finished) >= len(names) || names[len(p.Finished)] != p.Store || p.Count < 0 ||
		(p.Count == 0 && (len(p.Next) != 0 || p.Summary != (lthash.Summary{}))) ||
		(p.Count > 0 && (len(p.Next) < 2 || p.Next[len(p.Next)-1] != 0)) {
		return nil
	}
	for _, name := range names[:len(p.Finished)] {
		if n, ok := p.Finished[name]; !ok || n < 0 {
			return nil
		}
	}
	return &p
}

// A receipt reports the size of each completed store. Check the root
// nodes without scanning those stores again. Empty trees have no node.
func (p *auditPosition) checkCounts(src Source, roots map[string][]byte) (bool, error) {
	for name, count := range p.Finished {
		tree, err := openTree(src, name, p.Height, roots[name])
		if err != nil {
			return false, err
		}
		var size int64
		if tree.root != nil {
			root, err := tree.node(tree.root)
			if err != nil {
				return false, err
			}
			size = root.Size
		}
		if count != size {
			return false, nil
		}
	}
	return true, nil
}

// Only the serial background audit shares progress between stores.
type auditProgress struct {
	db        *pebble.DB
	logger    log.Logger
	lastSave  time.Time
	current   *storeAudit
	discarded bool
}

// Invalidate the prefix before any confirmation read. An interrupted
// confirmation must leave the next attempt a full walk, even on shutdown.
func (r *auditProgress) discard() error {
	if r == nil || r.discarded {
		return nil
	}
	r.discarded = true
	r.current = nil
	if err := r.db.Delete(prune.AuditCursorKey(), pebble.Sync); err != nil {
		return fmt.Errorf("clear audit progress: %w", err)
	}
	return nil
}

func (r *auditProgress) copyError(store string, err error) error {
	err = copyRead(store, err)
	if errors.Is(err, ErrCopyCorrupt) {
		if clearErr := r.discard(); clearErr != nil {
			return clearErr
		}
	}
	return err
}

func (r *auditProgress) save() {
	raw, err := json.Marshal(&r.current.auditPosition)
	if err == nil {
		data := binary.BigEndian.AppendUint32(nil, crc32.ChecksumIEEE(raw))
		err = r.db.Set(prune.AuditCursorKey(), append(data, raw...), pebble.NoSync)
	}
	if err != nil {
		r.logger.Error("cannot save flat comparison progress", "err", err)
	}
	r.lastSave = time.Now()
}

type storeAudit struct {
	auditPosition
	run     *auditProgress
	total   int64
	lastLog time.Time
}

func (a *storeAudit) begin(total int64) {
	if a.run == nil {
		return
	}
	a.total = total
	a.lastLog = time.Now()
	a.run.logger.Info("flat comparison store started", "store", a.Store, "continuing", a.Count > 0, "records", a.Count, "total", total)
}

func (a *storeAudit) match(key, value []byte) {
	a.Summary.Add(a.Store, key, value)
	a.Count++
	if a.run == nil {
		return
	}
	// The smallest key strictly above this match includes any flat-only
	// records before the next tree leaf. Never retain iterator memory.
	a.Next = append(append(a.Next[:0], key...), 0)
	if time.Since(a.run.lastSave) >= 10*time.Second {
		a.run.save()
	}
	if time.Since(a.lastLog) >= time.Minute {
		a.run.logger.Info("flat comparison progress", "store", a.Store, "records", a.Count, "total", a.total)
		a.lastLog = time.Now()
	}
}
