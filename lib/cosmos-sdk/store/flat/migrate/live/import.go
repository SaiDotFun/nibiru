// Package live copies the live records of an IAVL application database at one
// height into a flat database.
//
// The work is cut into subtrees of about 65,000 records. Each subtree is copied
// from the source, then checked in a second pass that walks the source tree,
// verifies every node hash up to the store root in the commit info, and
// compares each record with the one read back from the flat database. The
// store summaries come from that second read. An import that completes is
// therefore equal to the state behind the source's app hash. A subtree that
// differs is dropped and copied again through the source tree.
//
// Each subtree's records and its progress marker are written so that the marker
// is never durable without the records. After a kill, calling Import again
// continues with the unfinished subtrees. Summaries and the completion record
// are published together at the end, in one synced batch.
//
// The caller must keep the source height from being pruned until Import
// returns.
package live

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"sync"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gogotypes "github.com/cosmos/gogoproto/types"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Names under flat.NSMeta. This package is the only writer of "import/".
const (
	metaSource   = "import/source"   // CommitInfo of the source height, set first
	metaShard    = "import/shard/"   // progress of one subtree, removed at the end
	metaComplete = "import/complete" // Result as JSON, set last
)

const (
	defaultShardRecords = 1 << 16
	batchBytes          = 1 << 20
)

// Options configures Import. The zero value imports the source's latest height
// with half of the available CPUs.
type Options struct {
	// Height to import. Zero means the latest, or the height already started.
	Height int64
	// Workers is the number of subtrees handled at once.
	Workers int
	// Progress, if set, is called after each subtree, one call at a time.
	Progress func(Progress)

	shardRecords int64 // for tests
}

// Progress counts the records finished in a phase, "copy" or "verify",
// including those finished before a restart.
type Progress struct {
	Phase       string
	Done, Total int64
}

// StoreResult describes one imported store.
type StoreResult struct {
	Name    string `json:"name"`
	Records int64  `json:"records"`
	Bytes   int64  `json:"bytes"` // keys and values
	// Recopied counts subtrees whose first copy did not match the source tree.
	// Above zero, the source's fast index is probably damaged.
	Recopied int64 `json:"recopied,omitempty"`
}

// Result describes a completed import. AppHash is the source's app hash at
// Height, which the header at Height+1 carries. Compare them before trusting a
// source that came from elsewhere.
type Result struct {
	Height    int64         `json:"height"`
	AppHash   []byte        `json:"app_hash"`
	Timestamp time.Time     `json:"timestamp"` // block time recorded by the source
	Stores    []StoreResult `json:"stores"`    // ascending name order, empty stores included
}

// Completed returns the result of a finished import, or nil if dst has none.
func Completed(dst dbm.DB) (*Result, error) {
	raw, err := dst.Get(flat.MetaKey(metaComplete))
	if err != nil || raw == nil {
		return nil, err
	}
	var res Result
	if err := json.Unmarshal(raw, &res); err != nil {
		return nil, fmt.Errorf("%w: import result: %w", flat.ErrCorrupt, err)
	}
	return &res, nil
}

// Import copies and verifies one height of src into dst, which must be empty or
// hold an earlier import of the same commit. It returns at once if that import
// is complete.
func Import(ctx context.Context, src Source, dst dbm.DB, opts Options) (*Result, error) {
	info, err := loadSource(src, dst, opts.Height, true)
	if err != nil {
		return nil, err
	}
	if done, err := Completed(dst); err != nil || done != nil {
		return done, err
	}
	im := &importer{dst: dst, opts: opts}
	if im.opts.Workers <= 0 {
		im.opts.Workers = max(1, runtime.GOMAXPROCS(0)/2)
	}
	if im.opts.shardRecords == 0 {
		im.opts.shardRecords = defaultShardRecords
	}
	appHash := info.Hash()
	// Older binaries also listed memory stores, which have no state.
	info.StoreInfos = slices.DeleteFunc(info.StoreInfos, func(s storetypes.StoreInfo) bool {
		return s.CommitId.Version == 0 && len(s.CommitId.Hash) == 0
	})
	for _, store := range info.StoreInfos {
		t, err := openTree(src, store.Name, info.Version, store.CommitId.Hash)
		if err != nil {
			return nil, err
		}
		shards, err := t.shards(im.opts.shardRecords)
		if err != nil {
			return nil, err
		}
		for _, s := range shards {
			j := &job{shard: s}
			if err := j.load(dst); err != nil {
				return nil, err
			}
			im.jobs = append(im.jobs, j)
			im.total += s.size
		}
	}
	if err := im.run(ctx, "copy", stateCopied, im.copy); err != nil {
		return nil, err
	}
	if err := im.run(ctx, "verify", stateVerified, im.verify); err != nil {
		return nil, err
	}
	return im.publish(info, appHash)
}

// begin returns the commit info being imported. The first call for a flat
// database records it there, so a restart continues with the same height even if
// the source has moved on.
// VerifySource checks the recorded IAVL commit without starting a new import.
func VerifySource(src Source, dst dbm.DB) error {
	_, err := loadSource(src, dst, 0, false)
	return err
}

func loadSource(src Source, dst dbm.DB, height int64, allowNew bool) (*storetypes.CommitInfo, error) {
	started, err := dst.Get(flat.MetaKey(metaSource))
	if err != nil {
		return nil, err
	}
	if started != nil {
		var info storetypes.CommitInfo
		if err := info.Unmarshal(started); err != nil {
			return nil, fmt.Errorf("%w: import source: %w", flat.ErrCorrupt, err)
		}
		if height != 0 && height != info.Version {
			return nil, fmt.Errorf("flat database holds an import of height %d, not %d", info.Version, height)
		}
		if info.Version <= 0 {
			return nil, fmt.Errorf("%w: invalid import height %d", flat.ErrCorrupt, info.Version)
		}
		height = info.Version
	} else {
		if !allowNew {
			return nil, errors.New("flat database has no recorded import source")
		}
		it, err := dst.Iterator(nil, nil)
		if err != nil {
			return nil, err
		}
		used := it.Valid()
		if err := errors.Join(it.Error(), it.Close()); err != nil {
			return nil, err
		}
		if used {
			return nil, errors.New("flat database is not empty and has no import to continue")
		}
	}

	if height == 0 {
		raw, err := src.Get([]byte("s/latest"))
		if err != nil {
			return nil, err
		}
		if raw == nil {
			return nil, errors.New("the source has no committed height")
		}
		if err := gogotypes.StdInt64Unmarshal(&height, raw); err != nil {
			return nil, fmt.Errorf("source latest height: %w", err)
		}
	}
	raw, err := src.Get(fmt.Appendf(nil, "s/%d", height))
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, fmt.Errorf("%w: no commit info for height %d", ErrIncomplete, height)
	}
	if started != nil && !bytes.Equal(raw, started) {
		return nil, fmt.Errorf("the source's commit at height %d is not the one this import started from", height)
	}
	info := new(storetypes.CommitInfo)
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("source commit info: %w", err)
	}
	if info.Version != height || len(info.StoreInfos) == 0 {
		return nil, fmt.Errorf("%w: source commit info for height %d", flat.ErrCorrupt, height)
	}
	if started == nil {
		if err := dst.SetSync(flat.MetaKey(metaSource), raw); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(info.StoreInfos, func(a, b storetypes.StoreInfo) int { return cmp.Compare(a.Name, b.Name) })
	return info, nil
}

// Shard states, in order.
const (
	stateNew byte = iota
	stateCopied
	stateVerified
)

// job is one subtree and its persisted progress.
type job struct {
	shard
	state    byte
	recopied bool
	bytes    int64
	summary  lthash.Summary
}

// markerKey is the subtree's store and first key. The leftmost one has no
// first key, and no other can have an empty one.
func (j *job) markerKey() []byte {
	return append(flat.AppendEscaped(flat.MetaKey(metaShard), []byte(j.store)), j.start...)
}

// load reads the marker. One left by a different subtree with the same first
// key, from a binary that cuts stores differently, does not count.
func (j *job) load(dst dbm.DB) error {
	raw, err := dst.Get(j.markerKey())
	if err != nil || !bytes.HasPrefix(raw, j.hash) {
		return err
	}
	raw = raw[len(j.hash):]
	if len(raw) != 10+lthash.Size {
		return fmt.Errorf("%w: import progress of store %q", flat.ErrCorrupt, j.store)
	}
	j.state, j.recopied = raw[0], raw[1] == 1
	j.bytes = int64(binary.BigEndian.Uint64(raw[2:]))
	copy(j.summary[:], raw[10:])
	return nil
}

func (j *job) marker() []byte {
	out := append(bytes.Clone(j.hash), j.state, 0)
	if j.recopied {
		out[len(out)-1] = 1
	}
	return append(binary.BigEndian.AppendUint64(out, uint64(j.bytes)), j.summary[:]...)
}

// liveRange returns the bounds of the subtree's records in the flat database.
func (j *job) liveRange() (start, end []byte) {
	if j.end != nil {
		return flat.LiveKey(j.store, j.start), flat.LiveKey(j.store, j.end)
	}
	end = flat.LiveKey(j.store, nil)
	end[len(end)-1]++ // the escaped name ends in 0x01
	return flat.LiveKey(j.store, j.start), end
}

type importer struct {
	dst   dbm.DB
	opts  Options
	jobs  []*job
	total int64
}

// run brings every job to the wanted state.
func (im *importer) run(ctx context.Context, phase string, want byte, do func(context.Context, *job) error) error {
	var mu sync.Mutex
	var done int64
	report := func(n int64) {
		mu.Lock()
		defer mu.Unlock()
		done += n
		if im.opts.Progress != nil {
			im.opts.Progress(Progress{Phase: phase, Done: done, Total: im.total})
		}
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(im.opts.Workers)
	for _, j := range im.jobs {
		if j.state >= want {
			report(j.size)
			continue
		}
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := do(ctx, j); err != nil {
				return err
			}
			report(j.size)
			return nil
		})
	}
	return group.Wait()
}

// ErrIncomplete means that the source lacks part of the height, usually because
// a running node has pruned it. An import of that height cannot finish.
var ErrIncomplete = errors.New("the source does not have the complete height; " +
	"import a newer one into an empty database, from a checkpoint or snapshot if the node runs")

// errMismatch means that copied records are not the source tree's.
var errMismatch = fmt.Errorf("%w: records differ from the source tree", flat.ErrCorrupt)

// copy writes a subtree's records by the quickest route. Redoing a partly
// written one is harmless, because the source height does not change.
func (im *importer) copy(ctx context.Context, j *job) error {
	err := im.copyFrom(ctx, j, j.scan)
	if errors.Is(err, flat.ErrCorrupt) {
		return im.recopy(ctx, j)
	}
	return err
}

// recopy drops a subtree's flat records and copies them through the tree. The
// marker goes first, so a kill in between restarts the subtree.
func (im *importer) recopy(ctx context.Context, j *job) error {
	if err := im.dst.Delete(j.markerKey()); err != nil {
		return err
	}
	start, end := j.liveRange()
	if err := deleteRange(im.dst, start, end); err != nil {
		return err
	}
	j.recopied = true
	return im.copyFrom(ctx, j, j.walk)
}

func deleteRange(db dbm.DB, start, end []byte) error {
	it, err := db.Iterator(start, end)
	if err != nil {
		return err
	}
	defer it.Close()
	batch := db.NewBatch()
	defer func() { _ = batch.Close() }()
	for ; it.Valid(); it.Next() {
		if err := batch.Delete(it.Key()); err != nil {
			return err
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	return batch.Write()
}

func (im *importer) copyFrom(
	ctx context.Context, j *job, read func(ctx context.Context, visit func(key, value []byte) error) error,
) error {
	batch := im.dst.NewBatch()
	defer func() { _ = batch.Close() }()
	var summary lthash.Summary
	var count, size, pending int64
	err := read(ctx, func(key, value []byte) error {
		count++
		summary.Add(j.store, key, value)
		if err := batch.Set(flat.LiveKey(j.store, key), value); err != nil {
			return err
		}
		n := int64(len(key) + len(value))
		size += n
		if pending += n; pending < batchBytes {
			return nil
		}
		pending = 0
		if err := batch.Write(); err != nil {
			return err
		}
		batch = im.dst.NewBatch()
		return nil
	})
	if err != nil {
		return err
	}
	if count != j.size {
		return fmt.Errorf("%w: store %q has %d records from %X, its tree has %d",
			errMismatch, j.store, count, j.start, j.size)
	}
	// The marker is in the last batch. Batches reach the log in order, so a
	// marker that survives a crash implies that its records did.
	j.state, j.bytes, j.summary = stateCopied, size, summary
	if err := batch.Set(j.markerKey(), j.marker()); err != nil {
		return err
	}
	return batch.Write()
}

// verify checks a copied subtree and gives one that differs a second chance.
func (im *importer) verify(ctx context.Context, j *job) error {
	err := im.check(ctx, j)
	if errors.Is(err, errMismatch) {
		if err := im.recopy(ctx, j); err != nil {
			return err
		}
		err = im.check(ctx, j)
	}
	if err != nil {
		return err
	}
	j.state = stateVerified
	return im.dst.Set(j.markerKey(), j.marker())
}

// check compares the flat records with the source tree and recomputes the
// summary from what the flat database returns.
//
// Reading each leaf by its hash is most of the work. The fast index gives the
// one field a leaf's hash needs beyond the flat record, its version. If the hash
// of the two equals the one in the parent, the record is proven without reading
// the leaf. A wrong version cannot pass, so the index needs no trust here.
func (im *importer) check(ctx context.Context, j *job) error {
	it, err := im.dst.Iterator(j.liveRange())
	if err != nil {
		return err
	}
	defer it.Close()
	prefix := flat.LiveKey(j.store, nil)
	mismatch := func(key []byte) error {
		return fmt.Errorf("%w: store %q at key %X", errMismatch, j.store, key)
	}
	fast, err := j.fastIndex()
	if err != nil {
		return err
	}
	if fast != nil {
		defer fast.Close()
	}
	var summary lthash.Summary
	proven := func(hash []byte) (bool, error) {
		if err := ctx.Err(); err != nil || fast == nil || !it.Valid() {
			return false, err
		}
		key, value := it.Key()[len(prefix):], it.Value()
		for ; fast.Valid(); fast.Next() {
			fastKey, version, _, ok := j.fastEntry(fast)
			if order := bytes.Compare(fastKey, key); ok && order < 0 {
				continue // the tree supplied this record
			} else if !ok || order > 0 {
				return false, nil
			}
			if sum := iavlnode.LeafHash(version, key, value); !bytes.Equal(sum[:], hash) {
				return false, nil
			}
			summary.Add(j.store, key, value)
			it.Next()
			return true, nil
		}
		return false, fast.Error()
	}
	err = j.walkUnless(ctx, proven, func(key, value []byte) error {
		if !it.Valid() {
			if err := it.Error(); err != nil {
				return err
			}
			return mismatch(key)
		}
		gotKey, gotValue := it.Key()[len(prefix):], it.Value()
		if !bytes.Equal(gotKey, key) || !bytes.Equal(gotValue, value) {
			return mismatch(key)
		}
		summary.Add(j.store, gotKey, gotValue)
		it.Next()
		return nil
	})
	if err != nil {
		return err
	}
	if it.Valid() {
		return mismatch(it.Key()[len(prefix):])
	}
	if err := it.Error(); err != nil {
		return err
	}
	if summary != j.summary {
		return fmt.Errorf("%w: store %q summary changed on readback", errMismatch, j.store)
	}
	return nil
}

// publish writes the summaries, the served height and the result, and removes
// the progress markers, in one synced batch.
func (im *importer) publish(info *storetypes.CommitInfo, appHash []byte) (*Result, error) {
	res := &Result{Height: info.Version, AppHash: appHash, Timestamp: info.Timestamp}
	batch := im.dst.NewBatch()
	defer func() { _ = batch.Close() }()
	jobs := im.jobs
	for _, store := range info.StoreInfos {
		var summary lthash.Summary
		out := StoreResult{Name: store.Name}
		for ; len(jobs) > 0 && jobs[0].store == store.Name; jobs = jobs[1:] {
			j := jobs[0]
			summary.Merge(&j.summary)
			out.Records += j.size
			out.Bytes += j.bytes
			if j.recopied {
				out.Recopied++
			}
		}
		res.Stores = append(res.Stores, out)
		if err := batch.Set(flat.SummaryKey(store.Name), summary[:]); err != nil {
			return nil, err
		}
	}
	markers, err := dbm.IteratePrefix(im.dst, flat.MetaKey(metaShard))
	if err != nil {
		return nil, err
	}
	defer markers.Close()
	for ; markers.Valid(); markers.Next() {
		if err := batch.Delete(markers.Key()); err != nil {
			return nil, err
		}
	}
	if err := markers.Error(); err != nil {
		return nil, err
	}
	oldest := binary.BigEndian.AppendUint64(nil, uint64(info.Version))
	if err := batch.Set(backfill.OldestKey(), oldest); err != nil {
		return nil, err
	}
	raw, err := json.Marshal(res)
	if err != nil {
		return nil, err
	}
	if err := batch.Set(flat.MetaKey(metaComplete), raw); err != nil {
		return nil, err
	}
	return res, batch.WriteSync()
}
