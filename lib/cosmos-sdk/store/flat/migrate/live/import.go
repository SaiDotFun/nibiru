// Package live copies the live records of an IAVL application database at one
// height into a flat database.
//
// The work is cut into subtrees of up to 4,096 records by default. Import walks each one
// once. The walk checks every node hash up to the store root in the commit
// info, and only then writes the record, counts it and adds it to the subtree's
// summary. After all are written, a second phase reads the flat database back
// and requires the same count, bytes and summary. It does not touch the source.
// An import that completes is therefore equal to the state behind the source's
// app hash. A subtree that reads back differently is dropped and walked again.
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
	"slices"
	"sync"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gogotypes "github.com/cosmos/gogoproto/types"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Names under flat.NSMeta. This package is the only writer of "import/".
const (
	metaSource   = "import/source"   // CommitInfo of the source height, set first
	metaShard    = "import/shard/"   // progress of one subtree, removed at the end
	metaComplete = "import/complete" // Result as JSON, set last
)

const (
	defaultImportWorkers = 16
	defaultShardRecords  = 1 << 16 // comparison and the previous import limit
	importShardRecords   = 1 << 12
	batchBytes           = 1 << 20
)

// Options configures Import. The zero value imports the source's latest height
// with a fixed number of concurrent disk readers.
type Options struct {
	// Height to import. Zero means the latest, or the height already started.
	Height int64
	// Direct marks a mandatory import at the switch, excluding repairs.
	Direct bool
	// Preload receives a hint before the first pending shard of each store.
	// Its context expires when copying ends. It must not wait for disk reads.
	// The channel closes after the last successful copy in this store.
	Preload func(context.Context, string, <-chan struct{})
	// Workers is the number of subtrees handled at once.
	Workers int
	// Progress, if set, is called after each subtree, one call at a time.
	Progress func(Progress)
	// BeforeWrite checks available space for the next batch of live
	// records. It can be called by several workers at once.
	BeforeWrite func(bytes int64) error

	shardRecords int64 // for tests
}

// Progress counts the records finished in a phase, including those finished
// before a restart. "copy" walks the source tree and is most of the work.
// "verify" reads the flat database back.
type Progress struct {
	Phase       string
	Done, Total int64
	Bytes       int64 // key and value bytes completed in this phase
}

// StoreResult describes one imported store.
type StoreResult struct {
	Name    string `json:"name"`
	Records int64  `json:"records"`
	Bytes   int64  `json:"bytes"` // keys and values
	// Recopied counts subtrees that the flat database did not return as written.
	// Above zero, suspect the disk under it.
	Recopied int64 `json:"recopied,omitempty"`
}

// Result describes a completed import. AppHash is the source's app hash at
// Height, which the header at Height+1 carries. Compare them before trusting a
// source that came from elsewhere.
type Result struct {
	Direct    bool          `json:"direct,omitempty"`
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
		im.opts.Workers = defaultImportWorkers
	}
	if im.opts.shardRecords == 0 {
		im.opts.shardRecords = importShardRecords
	}
	appHash := info.Hash()
	// Older binaries also listed memory stores, which have no state.
	info.StoreInfos = slices.DeleteFunc(info.StoreInfos, func(s storetypes.StoreInfo) bool {
		return s.CommitId.Version == 0 && len(s.CommitId.Hash) == 0
	})
	// Discovery uses the same limit as copy and readback. Keep each store
	// in its original slot so publication does not depend on read order.
	discovery, scan := errgroup.WithContext(ctx)
	discovery.SetLimit(im.opts.Workers)
	stores := make([][]*job, len(info.StoreInfos))
	for i, store := range info.StoreInfos {
		discovery.Go(func() error {
			if err := scan.Err(); err != nil {
				return err
			}
			t, err := openTree(src, store.Name, info.Version, store.CommitId.Hash)
			if err != nil {
				return err
			}
			shards, left, err := t.split(scan, im.opts.shardRecords, dst, discovery)
			if err != nil {
				return err
			}
			for _, s := range shards {
				j := &job{shard: s}
				if err := j.load(dst); err != nil {
					return copyRead(t.store, err)
				}
				stores[i] = append(stores[i], j)
				left -= s.size
			}
			if left != 0 {
				return fmt.Errorf("%w: the root of store %q commits to %d more records than its subtrees",
					flat.ErrCorrupt, store.Name, left)
			}
			return nil
		})
	}
	if err := discovery.Wait(); err != nil {
		return nil, err
	}
	for _, jobs := range stores {
		im.jobs = append(im.jobs, jobs...)
		for _, j := range jobs {
			im.total += j.size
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

// VerifySource checks the recorded IAVL commit without starting a new import.
func VerifySource(src Source, dst dbm.DB) error {
	_, err := loadSource(src, dst, 0, false)
	return err
}

// loadSource returns the commit info being imported. The first call for a flat
// database records it there, so a restart continues with the same height even if
// the source has moved on.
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

// Shard states, in order. The old two are only read. Binaries that wrote them
// copied records from the fast index first and proved them in the verify phase.
const (
	stateNew byte = iota
	stateOldCopied
	stateOldVerified
	stateCopied   // proven against the tree and written
	stateVerified // and read back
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
	switch j.state = raw[0]; j.state {
	case stateOldCopied:
		j.state = stateNew
		return nil
	case stateOldVerified:
		j.state = stateVerified
	case stateCopied, stateVerified:
	default:
		return fmt.Errorf("%w: import progress of store %q has state %d", flat.ErrCorrupt, j.store, j.state)
	}
	j.recopied = raw[1] == 1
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

// markerRange returns the bounds of all markers for parts of the subtree,
// including those of a binary that cuts stores differently.
func (j *job) markerRange() (start, end []byte) {
	if j.end != nil {
		return j.markerKey(), append(flat.AppendEscaped(flat.MetaKey(metaShard), []byte(j.store)), j.end...)
	}
	end = flat.AppendEscaped(flat.MetaKey(metaShard), []byte(j.store))
	end[len(end)-1]++ // the escaped name ends in 0x01
	return j.markerKey(), end
}

type importer struct {
	dst   dbm.DB
	opts  Options
	jobs  []*job
	total int64
}

// run brings every job to the wanted state.
func (im *importer) run(ctx context.Context, phase string, want byte, do func(context.Context, *job) error) error {
	// A hint for the next store can precede completion of this store's
	// last readers. Only the background preloader waits for them.
	type readers struct {
		left     int
		finished chan struct{}
	}
	var stores map[string]*readers
	if want == stateCopied && im.opts.Preload != nil {
		stores = make(map[string]*readers)
		for _, j := range im.jobs {
			if j.state >= want {
				continue
			}
			if stores[j.store] == nil {
				stores[j.store] = &readers{finished: make(chan struct{})}
			}
			stores[j.store].left++
		}
	}
	var mu sync.Mutex
	var done, size int64
	report := func(j *job, active *readers) {
		mu.Lock()
		defer mu.Unlock()
		if active != nil {
			active.left--
			if active.left == 0 {
				close(active.finished)
			}
		}
		done += j.size
		size += j.bytes
		if im.opts.Progress != nil {
			im.opts.Progress(Progress{Phase: phase, Done: done, Total: im.total, Bytes: size})
		}
	}
	group, ctx := errgroup.WithContext(ctx)
	group.SetLimit(im.opts.Workers)
	var previous string
	for _, j := range im.jobs {
		if j.state >= want {
			report(j, nil)
			continue
		}
		active := stores[j.store]
		if active != nil && previous != j.store {
			previous = j.store
			im.opts.Preload(ctx, j.store, active.finished)
		}
		group.Go(func() error {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := do(ctx, j); err != nil {
				return err
			}
			report(j, active)
			return nil
		})
	}
	return group.Wait()
}

// ErrIncomplete means that the source lacks part of the height, usually because
// a running node has pruned it. An import of that height cannot finish.
var ErrIncomplete = errors.New("the source does not have the complete height; " +
	"import a newer one into an empty database, from a checkpoint or snapshot if the node runs")

// errMismatch means that the flat database did not return what was written.
var errMismatch = fmt.Errorf("%w: records changed on readback", flat.ErrCorrupt)

// copy walks a subtree and writes the records it proves. What an interrupted
// import, or one by an older binary, left in the subtree's range goes first.
// Its markers go before its records, so a kill in between restarts the subtree.
func (im *importer) copy(ctx context.Context, j *job) error {
	for _, bounds := range []func() (start, end []byte){j.markerRange, j.liveRange} {
		if err := deleteRange(im.dst, bounds); err != nil {
			return copyRead(j.store, err)
		}
	}
	batch := im.dst.NewBatch()
	defer func() { _ = batch.Close() }()
	var summary lthash.Summary
	var count, size, pending int64
	write := func() error {
		if im.opts.BeforeWrite != nil {
			if err := im.opts.BeforeWrite(pending); err != nil {
				return err
			}
		}
		pending = 0
		return batch.Write()
	}
	var last []byte
	err := j.walkProven(ctx, func(key, value []byte) error {
		// No hash covers the keys that a branch holds, which set the bounds.
		if count > 0 && bytes.Compare(key, last) <= 0 ||
			bytes.Compare(key, j.start) < 0 || j.end != nil && bytes.Compare(key, j.end) >= 0 {
			return fmt.Errorf("%w: store %q key %X is out of order or outside its subtree", flat.ErrCorrupt, j.store, key)
		}
		last = append(last[:0], key...)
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
		if err := write(); err != nil {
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
			flat.ErrCorrupt, j.store, count, j.start, j.size)
	}
	// The marker is in the last batch. Batches reach the log in order, so a
	// marker that survives a crash implies that its records did.
	j.state, j.bytes, j.summary = stateCopied, size, summary
	if err := batch.Set(j.markerKey(), j.marker()); err != nil {
		return err
	}
	return write()
}

func deleteRange(db dbm.DB, bounds func() (start, end []byte)) error {
	it, err := db.Iterator(bounds())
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

// verify reads a subtree back and gives one that differs a second chance.
func (im *importer) verify(ctx context.Context, j *job) error {
	err := im.readBack(ctx, j)
	if errors.Is(err, errMismatch) {
		j.recopied = true
		if err := im.copy(ctx, j); err != nil {
			return err
		}
		err = im.readBack(ctx, j)
	}
	if err != nil {
		return copyRead(j.store, err)
	}
	j.state = stateVerified
	return im.dst.Set(j.markerKey(), j.marker())
}

// readBack requires the flat database to return the records that copy proved
// and nothing else. The summary covers every byte of each key and value.
func (im *importer) readBack(ctx context.Context, j *job) error {
	it, err := im.dst.Iterator(j.liveRange())
	if err != nil {
		return err
	}
	defer it.Close()
	prefix := flat.LiveKey(j.store, nil)
	var summary lthash.Summary
	var count, size int64
	for ; it.Valid(); it.Next() {
		if err := ctx.Err(); err != nil {
			return err
		}
		key, value := it.Key()[len(prefix):], it.Value()
		count++
		size += int64(len(key) + len(value))
		summary.Add(j.store, key, value)
	}
	if err := it.Error(); err != nil {
		return err
	}
	if count != j.size || size != j.bytes || summary != j.summary {
		return fmt.Errorf("%w: store %q from %X returned %d records of %d bytes, not %d of %d, or other contents",
			errMismatch, j.store, j.start, count, size, j.size, j.bytes)
	}
	return nil
}

// publish writes the summaries, the served height and the result, and removes
// the progress markers, in one synced batch.
func (im *importer) publish(info *storetypes.CommitInfo, appHash []byte) (*Result, error) {
	res := &Result{Direct: im.opts.Direct, Height: info.Version, AppHash: appHash, Timestamp: info.Timestamp}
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
