package live

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"

	"github.com/cockroachdb/pebble"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// maxKeys is how many keys a Difference names per store.
const maxKeys = 10

// CompareOptions configures Compare.
type CompareOptions struct {
	// Workers is the number of subtrees read at once. Zero means one.
	Workers int
	// Limiter, if set, is charged one token per read of the source. A record
	// costs about two reads, one for its leaf and one for a branch.
	Limiter *rate.Limiter
	// Progress, if set, is called after each subtree, one call at a time, in the
	// one phase "compare". Total is final from the first call. The pass that
	// names the keys of a store that differs comes after it and is not reported.
	Progress func(Progress)

	shardRecords int64 // for tests
}

// Difference means that a flat copy does not hold the state that the source
// committed. Failed reads and a cancelled context are other errors.
type Difference struct {
	Height int64
	Stores []StoreDifference // ascending name order
}

// StoreDifference describes one store that differs.
type StoreDifference struct {
	Store  string
	Reason string
	Keys   []KeyDifference // the first ones, ascending
}

// KeyDifference is a key with its two records.
type KeyDifference struct {
	Key          []byte
	Source, Copy flat.Value
}

func (d *Difference) Error() string {
	var out strings.Builder
	fmt.Fprintf(&out, "the flat copy differs from the source at height %d", d.Height)
	for _, s := range d.Stores {
		fmt.Fprintf(&out, "; store %q: %s", s.Store, s.Reason)
		for i, k := range s.Keys {
			fmt.Fprintf(&out, "%s %X (%s)", []string{", first keys", ","}[min(i, 1)], k.Key, k.kind())
		}
	}
	return out.String()
}

func (k KeyDifference) kind() string {
	switch {
	case !k.Copy.Present:
		return "missing in the copy"
	case !k.Source.Present:
		return "only in the copy"
	}
	return "other value"
}

// Compare checks that the flat copy committed exactly the state that src, an
// IAVL application database, has at height. It returns the number of records
// read, and a *Difference if the two are not equal.
//
// It reads every record of src through its tree, with each node checked against
// the app hash, and compares each store's summary with the one that the copy
// committed at height. That the copy's records match its own summaries is for
// lthash/verify to check. Only if a store differs are its records read from the
// copy too, to name the first keys.
//
// The copy must have reached height and may go on committing and pruning,
// because Compare pins it at the start. The caller must keep src from pruning
// height, for example by passing a checkpoint. Neither database is written.
func Compare(ctx context.Context, src Source, copied *pebble.DB, height int64, opts CompareOptions) (int64, error) {
	pinned, err := history.NewReader(copied, height)
	if err != nil {
		return 0, err
	}
	records, err := compare(ctx, LimitReads(ctx, src, opts.Limiter), copied, pinned, opts)
	return records, errors.Join(err, pinned.Close())
}

func compare(
	ctx context.Context, src Source, copied *pebble.DB, pinned *history.Reader, opts CompareOptions,
) (int64, error) {
	height := pinned.Height()
	got, _, err := copiedHashes(copied, height)
	if err != nil {
		return 0, err
	}
	want, err := sourceHashes(src, height)
	if err != nil {
		return 0, err
	}
	if opts.shardRecords == 0 {
		opts.shardRecords = defaultShardRecords
	}

	var (
		mu        sync.Mutex
		records   int64
		total     int64
		summaries = map[string]*lthash.Summary{}
		trees     = map[string]*tree{}
	)
	for store, hash := range want {
		t, err := openTree(src, store, height, hash)
		if err != nil {
			return 0, err
		}
		trees[store], summaries[store] = t, new(lthash.Summary)
		if t.root == nil {
			continue
		}
		root, err := t.node(t.root)
		if err != nil {
			return 0, err
		}
		total += root.Size
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(max(1, opts.Workers))
	read := func() error {
		for store, t := range trees {
			sum := summaries[store]
			shards, _, err := t.shards(opts.shardRecords)
			if err != nil {
				return err
			}
			for _, s := range shards {
				group.Go(func() error {
					var part lthash.Summary
					var count int64
					if err := s.walk(groupCtx, func(key, value []byte) error {
						part.Add(s.store, key, value)
						count++
						return nil
					}); err != nil {
						return err
					}
					mu.Lock()
					defer mu.Unlock()
					sum.Merge(&part)
					records += count
					if opts.Progress != nil {
						opts.Progress(Progress{Phase: "compare", Done: records, Total: total})
					}
					return nil
				})
			}
		}
		return nil
	}
	err = read()
	if waitErr := group.Wait(); waitErr != nil {
		err = waitErr
	}
	if err != nil {
		return 0, err
	}

	diff := &Difference{Height: height}
	for store, sum := range summaries {
		hash, ok := got[store]
		sumHash := sum.Checksum()
		switch {
		case !ok:
			diff.Stores = append(diff.Stores, StoreDifference{Store: store, Reason: "not in the copy"})
		case !bytes.Equal(hash, sumHash[:]):
			diff.Stores = append(diff.Stores, StoreDifference{Store: store, Reason: "the records differ"})
		}
	}
	for store := range got {
		if _, ok := want[store]; !ok {
			diff.Stores = append(diff.Stores, StoreDifference{Store: store, Reason: "only in the copy"})
		}
	}
	if len(diff.Stores) == 0 {
		return records, nil
	}
	slices.SortFunc(diff.Stores, func(a, b StoreDifference) int { return strings.Compare(a.Store, b.Store) })
	for i := range diff.Stores {
		d := &diff.Stores[i]
		if d.Keys, err = differentKeys(ctx, trees[d.Store], pinned, d.Store, maxKeys, false, nil); err != nil {
			// The difference is certain. Only its keys are not known.
			return records, errors.Join(diff, fmt.Errorf("find the keys that differ in store %q: %w", d.Store, err))
		}
	}
	return records, diff
}

// copiedHashes returns the checksum of each store's summary at height.
func copiedHashes(copied *pebble.DB, height int64) (map[string][]byte, []byte, error) {
	raw, closer, err := copied.Get(history.CommitInfoKey(height))
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil, fmt.Errorf("%w: the copy has no commit info for height %d", flat.ErrPruned, height)
	} else if err != nil {
		return nil, nil, err
	}
	defer closer.Close()
	hashes, err := storeHashes(raw, height)
	digest := sha256.Sum256(raw)
	return hashes, digest[:], err
}

func sourceHashes(src Source, height int64) (map[string][]byte, error) {
	raw, err := src.Get(fmt.Appendf(nil, "s/%d", height))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("the source has no commit info for height %d", height)
	}
	return storeHashes(raw, height)
}

func storeHashes(raw []byte, height int64) (map[string][]byte, error) {
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("%w: commit info for height %d: %w", flat.ErrCorrupt, height, err)
	}
	if info.Version != height {
		return nil, fmt.Errorf("%w: commit info for height %d has height %d", flat.ErrCorrupt, height, info.Version)
	}
	hashes := map[string][]byte{}
	for _, s := range info.StoreInfos {
		// Older binaries also listed memory stores, which have no state.
		if s.CommitId.Version != 0 || len(s.CommitId.Hash) != 0 {
			hashes[s.Name] = s.CommitId.Hash
		}
	}
	return hashes, nil
}

var errEnough = errors.New("enough keys")

// FlatReadError identifies where to reopen an interrupted comparison iterator.
// Damage still goes through the separate confirmation path.
type FlatReadError struct {
	Place []byte
	err   error
}

func (e *FlatReadError) Error() string { return e.err.Error() }
func (e *FlatReadError) Unwrap() error { return e.err }

func flatRead(store string, start []byte, err error) error {
	err = copyRead(store, err)
	if err == nil {
		return err
	}
	return &FlatReadError{Place: flat.LiveKey(store, start), err: err}
}

// differentKeys reads both sides of a store in key order and returns the first
// keys whose records differ. t is nil if the source does not have the store.
func differentKeys(ctx context.Context, t *tree, pinned *history.Reader, store string, limit int, fallback bool, audit *storeAudit) (out []KeyDifference, err error) {
	var start []byte
	if audit != nil {
		start = bytes.Clone(audit.Next)
	}
	it, err := pinned.Iterator(store, start, nil, false)
	if err != nil {
		return nil, flatRead(store, start, err)
	}
	defer func() { err = errors.Join(err, flatRead(store, start, it.Close())) }()
	// The initial seek can fail before either side supplies its first key.
	if err := it.Error(); err != nil {
		return nil, flatRead(store, start, err)
	}
	add := func(key []byte, source, copied flat.Value) error {
		out = append(out, KeyDifference{Key: bytes.Clone(key), Source: source, Copy: copied})
		if len(out) == limit {
			return errEnough
		}
		return ctx.Err()
	}
	present := func(value []byte) flat.Value { return flat.Value{Present: true, Bytes: bytes.Clone(value)} }
	// onlyCopied reports the copy's keys below end, or all that are left.
	onlyCopied := func(end []byte) error {
		for ; it.Valid() && (end == nil || bytes.Compare(it.Key(), end) < 0); it.Next() {
			if err := add(it.Key(), flat.Value{}, present(it.Value())); err != nil {
				return err
			}
		}
		return flatRead(store, end, it.Error())
	}
	if audit != nil && (t == nil || t.root == nil) {
		audit.begin(0)
	}
	if t != nil && t.root != nil {
		root, nodeErr := t.node(t.root)
		if nodeErr != nil {
			return nil, nodeErr
		}
		part := shard{tree: t, hash: t.root, root: root}
		if audit != nil {
			audit.begin(root.Size)
		}
		visit := func(key, value []byte) error {
			if err := onlyCopied(key); err != nil {
				return err
			}
			if !it.Valid() || !bytes.Equal(it.Key(), key) {
				return add(key, present(value), flat.Value{})
			}
			copied := it.Value()
			if !bytes.Equal(copied, value) {
				if err := add(key, present(value), present(copied)); err != nil {
					return err
				}
			} else if audit != nil {
				audit.match(it.Key(), copied)
			}
			it.Next()
			if err := it.Error(); err != nil {
				return flatRead(store, append(bytes.Clone(key), 0), err)
			}
			return nil
		}
		if fallback {
			err = part.walkProven(ctx, visit)
		} else {
			err = part.walkUnless(ctx, start, nil, visit)
		}
	}
	if err == nil {
		err = onlyCopied(nil)
	}
	if errors.Is(err, errEnough) {
		err = nil
	}
	return out, err
}

// LimitReads charges each point lookup to the same budget, including retries.
// Sequential iterator steps do not consume tokens.
func LimitReads(ctx context.Context, src Source, limiter *rate.Limiter) Source {
	return limitedSource{src, ctx, limiter}
}

type limitedSource struct {
	Source
	ctx     context.Context
	limiter *rate.Limiter
}

func (s limitedSource) Get(key []byte) ([]byte, error) {
	if err := s.ctx.Err(); err != nil {
		return nil, err
	}
	if s.limiter != nil {
		if err := s.limiter.Wait(s.ctx); err != nil {
			return nil, err
		}
	}
	return s.Source.Get(key)
}
