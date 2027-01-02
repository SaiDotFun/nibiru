// Package prune deletes flat-store history that no retained height can read.
//
// A reverse record at height J holds the state before block J, so it only
// serves heights below J. Once the oldest readable height is the cutoff L,
// every record with J <= L can go. The pruner finds those records through the
// changed-key list, which is ordered by height, and deletes a record together
// with its list entry. It never touches live records or summaries, so nodes
// with different settings compute the same app hash.
//
// Committed never waits for a pass, but both write to the same disk. Background
// passes therefore rest between batches. As the backlog grows they rest less,
// and a pass without rests can make commits much slower. If blocks still commit
// faster than history is deleted, the database holds more history than the
// settings ask for, without a fixed limit, until commits slow down. The pruner
// logs an error with the number of heights it has fallen behind. Reads and app
// hashes are not affected.
package prune

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
)

// defaultBatchBytes bounds one deletion batch, about 5,000 records.
const defaultBatchBytes = 1 << 20

// restFactor makes a background pass rest this many times as long as each
// batch took. Without it, a long pass fills the database's write buffers and
// block commits stall for seconds. A slower disk gets longer rests.
const restFactor = 4

// defaultFullSpeedLag is how many heights the backlog may grow before background
// passes stop resting. Rests shrink evenly up to there. Otherwise a node that
// syncs blocks faster than resting passes delete them piles up history without
// limit.
const defaultFullSpeedLag = 1_000

// maxSleep is how long a rest goes on before its length is worked out again.
const maxSleep = 50 * time.Millisecond

var cutoffKey = flat.MetaKey("prune/cutoff")
var comparisonKey = flat.MetaKey("switch/compare")

// HoldComparison pins the last IAVL height before handoff. Unlike a live
// reader, this pin must survive a restart in the middle of the comparison.
func HoldComparison(db *pebble.DB, height int64) error {
	if height < 1 {
		return fmt.Errorf("invalid comparison height %d", height)
	}
	b := db.NewBatch()
	defer b.Close()
	if err := b.Set(comparisonKey, binary.BigEndian.AppendUint64(nil, uint64(height)), nil); err != nil {
		return err
	}
	return commitComparison(b)
}

// AuditCursorKey holds partial work for the pending comparison only.
func AuditCursorKey() []byte { return flat.MetaKey("switch/audit-cursor") }

func commitComparison(b *pebble.Batch) error {
	if err := b.Delete(AuditCursorKey(), nil); err != nil {
		return err
	}
	return b.Commit(pebble.Sync)
}

// PendingComparison returns zero when no comparison is outstanding.
func PendingComparison(r pebble.Reader) (int64, error) {
	value, closer, err := r.Get(comparisonKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(value) != 8 || int64(binary.BigEndian.Uint64(value)) <= 0 {
		return 0, fmt.Errorf("%w: invalid comparison height", flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(value)), nil
}

type comparisonReceipt struct {
	Height  int64
	Hash    []byte
	Records map[string]int64
}

// ComparisonDeadlineKey holds the local signing deadline after a read error.
// It is cleared atomically with the successful comparison.
func ComparisonDeadlineKey() []byte { return flat.MetaKey("switch/comparison-deadline") }

var passedKey = flat.MetaKey("switch/compared")
var incompleteKey = flat.MetaKey("switch/incomplete")

// RecordIncomplete releases the replay hold after loss of the source.
// This is never a pass and cannot authorize any deletion from IAVL.
func RecordIncomplete(db *pebble.DB, height int64, cause error) error {
	pending, err := PendingComparison(db)
	if err != nil {
		return err
	}
	if height <= 0 || pending != height || cause == nil {
		return fmt.Errorf("invalid incomplete comparison at %d", height)
	}
	b := db.NewBatch()
	defer b.Close()
	if err := b.Set(incompleteKey, fmt.Appendf(nil, "height %d: %v", height, cause), nil); err != nil {
		return err
	}
	if err := b.Delete(passedKey, nil); err != nil {
		return err
	}
	if err := b.Delete(comparisonKey, nil); err != nil {
		return err
	}
	return commitComparison(b)
}

// FinishComparison publishes the store counts and releases the hold atomically.
func FinishComparison(db *pebble.DB, height int64, hash []byte, counts map[string]int64) error {
	pending, err := PendingComparison(db)
	if err != nil {
		return err
	}
	if pending != height || height <= 0 || len(hash) == 0 || len(counts) == 0 {
		return fmt.Errorf("incomplete comparison at %d (pending %d)", height, pending)
	}
	raw, err := json.Marshal(comparisonReceipt{height, hash, counts})
	if err != nil {
		return err
	}
	b := db.NewBatch()
	defer b.Close()
	if err := b.Delete(ComparisonDeadlineKey(), nil); err != nil {
		return err
	}
	if err := b.Set(passedKey, raw, nil); err != nil {
		return err
	}
	if err := b.Delete(comparisonKey, nil); err != nil {
		return err
	}
	return commitComparison(b)
}

// ComparisonPassed requires positive evidence for this specific IAVL root.
func ComparisonPassed(r pebble.Reader, height int64, hash []byte) (bool, error) {
	pending, err := PendingComparison(r)
	if err != nil || pending != 0 {
		return false, err
	}
	raw, closer, err := r.Get(passedKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer closer.Close()
	var receipt comparisonReceipt
	if err := json.Unmarshal(raw, &receipt); err != nil {
		return false, err
	}
	return receipt.Height == height && bytes.Equal(receipt.Hash, hash) && len(receipt.Records) > 0, nil
}

// Cutoff returns the persisted cutoff: the oldest height pruning has left
// readable, or 0 if nothing was ever pruned. Pass the reader's own database
// snapshot, so that the cutoff and the records come from the same view.
func Cutoff(r pebble.Reader) (int64, error) {
	bz, closer, err := r.Get(cutoffKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(bz) != 8 || binary.BigEndian.Uint64(bz) > math.MaxInt64 {
		return 0, fmt.Errorf("%w: prune cutoff %x", flat.ErrCorrupt, bz)
	}
	return int64(binary.BigEndian.Uint64(bz)), nil
}

// Pruner applies the node's pruning settings to one database. Create at most
// one per database. It is safe for concurrent use.
type Pruner struct {
	db               *pebble.DB
	opts             pruningtypes.PruningOptions
	snapshotInterval uint64
	batchBytes       int
	fullSpeedLag     int64

	logger            log.Logger
	beforeBatchCommit func() // test hook

	ctx    context.Context
	cancel context.CancelFunc
	wg     sync.WaitGroup

	passMu sync.Mutex // held for a whole deletion pass

	mu        sync.Mutex // guards the fields below
	cutoff    int64
	pins      map[int64]int
	snapshots map[int64]struct{}
	tip       int64 // last committed height
	dueTip    int64 // tip of the next background pass, 0 if none is due
	running   bool
	err       error // first failure; pruning stops for good
}

// New loads the persisted cutoff. An interrupted pass resumes with the next
// one, because its remaining list entries are still below the cutoff.
func New(
	db *pebble.DB, opts pruningtypes.PruningOptions, snapshotInterval uint64,
) (*Pruner, error) {
	cutoff, err := Cutoff(db)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithCancel(context.Background())
	return &Pruner{
		db:               db,
		opts:             opts,
		snapshotInterval: snapshotInterval,
		batchBytes:       defaultBatchBytes,
		logger:           log.NewNopLogger(),
		fullSpeedLag:     defaultFullSpeedLag,
		ctx:              ctx,
		cancel:           cancel,
		cutoff:           cutoff,
		pins:             map[int64]int{},
		snapshots:        map[int64]struct{}{},
	}, nil
}

// SetLogger sets where the pruner reports that it is falling behind. Call it
// before the first Committed.
func (p *Pruner) SetLogger(logger log.Logger) { p.logger = logger }

// Committed tells the pruner that height is durable. Call it before starting a
// state-sync snapshot of that height: snapshot heights stay readable until
// SnapshotDone. At every pruning interval it starts a background pass and
// returns without waiting. It reports the failure of an earlier pass.
func (p *Pruner) Committed(height int64) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return p.err
	}
	p.tip = height
	if p.snapshotInterval > 0 && uint64(height)%p.snapshotInterval == 0 {
		p.snapshots[height] = struct{}{}
	}
	if p.opts.Strategy == pruningtypes.PruningNothing || p.opts.Interval == 0 ||
		uint64(height)%p.opts.Interval != 0 || p.ctx.Err() != nil {
		return nil
	}
	p.dueTip = height
	if !p.running {
		p.running = true
		p.wg.Add(1)
		go p.runDue()
	}
	return nil
}

func (p *Pruner) runDue() {
	defer p.wg.Done()
	var pace *pacer
	for {
		p.mu.Lock()
		tip := p.dueTip
		p.dueTip = 0
		if tip == 0 || p.err != nil || p.ctx.Err() != nil {
			p.running = false
			p.mu.Unlock()
			return
		}
		p.mu.Unlock()
		if pace == nil {
			pace = &pacer{p: p, seen: tip, warnAt: 2 * p.fullSpeedLag}
		}
		// prune records its own failure for the next Committed call.
		_, _ = p.prune(p.ctx, tip, pace.rest)
	}
}

// SnapshotDone releases a snapshot height, whether or not the snapshot
// succeeded.
func (p *Pruner) SnapshotDone(height int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.snapshots, height)
}

// Pin keeps height and everything above it readable until release is called.
// It fails with flat.ErrPruned if height is already below the cutoff. A read
// that holds a database snapshot does not need a pin. Pins do not survive a
// restart.
func (p *Pruner) Pin(height int64) (release func(), err error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if height < p.cutoff {
		return nil, fmt.Errorf("%w: height %d, oldest %d", flat.ErrPruned, height, p.cutoff)
	}
	p.pins[height]++
	return sync.OnceFunc(func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		if p.pins[height]--; p.pins[height] == 0 {
			delete(p.pins, height)
		}
	}), nil
}

// Prune runs one pass for the given tip at full speed and returns the number of
// history records deleted. Cancelling ctx stops it between batches.
func (p *Pruner) Prune(ctx context.Context, tip int64) (deleted int, err error) {
	return p.prune(ctx, tip, noRest)
}

// pacer sets the rests of consecutive background passes. It counts across
// passes: if each pass started from zero, each could end a little further behind
// than the last.
type pacer struct {
	p      *Pruner
	seen   int64 // last committed height at the previous batch
	behind int64 // growth of the backlog since it was smallest
	warnAt int64 // growth that is reported next
}

// rest returns how long to wait after a batch that deleted the given number of
// heights and took worked (see restFunc). A pass that catches up keeps its full
// rests, however long it takes.
func (c *pacer) rest(heights int64, worked time.Duration) time.Duration {
	c.p.mu.Lock()
	tip := c.p.tip
	c.p.mu.Unlock()
	c.behind = max(c.behind+tip-c.seen-heights, 0)
	c.seen = tip
	if c.behind >= c.warnAt {
		c.p.logger.Error("pruning is slower than block commits, so old history is using more disk",
			"heights_behind", c.behind)
		c.warnAt = 2 * c.behind
	}
	left := max(c.p.fullSpeedLag-c.behind, 0)
	return time.Duration(restFactor * float64(worked) * float64(left) / float64(c.p.fullSpeedLag))
}

// restFunc is called after each batch with the number of heights it finished
// and the time it took, and again during the rest with no new heights. It
// returns how long the whole rest should be.
type restFunc func(heights int64, worked time.Duration) time.Duration

func noRest(int64, time.Duration) time.Duration { return 0 }

func (p *Pruner) prune(
	ctx context.Context, tip int64, rest restFunc,
) (deleted int, err error) {
	p.passMu.Lock()
	defer p.passMu.Unlock()

	cutoff, err := p.advance(tip)
	if err == nil {
		deleted, err = p.deleteThrough(ctx, cutoff, rest)
	}
	if err != nil && ctx.Err() == nil {
		p.mu.Lock()
		p.err = err
		p.mu.Unlock()
	}
	return deleted, err
}

// advance raises the cutoff as far as the settings, pins and snapshots allow
// and persists it before any record it covers is deleted.
func (p *Pruner) advance(tip int64) (int64, error) {
	pending, err := PendingComparison(p.db)
	if err != nil {
		return 0, err
	}
	p.mu.Lock()
	if p.err != nil {
		defer p.mu.Unlock()
		return 0, p.err
	}
	next := oldestKept(p.opts, tip)
	if pending > 0 {
		next = min(next, pending)
	}
	for height := range p.pins {
		next = min(next, height)
	}
	for height := range p.snapshots {
		next = min(next, height)
	}
	if next <= p.cutoff {
		defer p.mu.Unlock()
		return p.cutoff, nil
	}
	// Refuse new pins below next from here on. The sync happens outside the
	// lock so that it cannot delay a commit.
	p.cutoff = next
	p.mu.Unlock()

	if err := p.persist(next); err != nil {
		return 0, fmt.Errorf("persist prune cutoff %d: %w", next, err)
	}
	return next, nil
}

// persist syncs the cutoff and drops the commit info of every height below it.
func (p *Pruner) persist(cutoff int64) (err error) {
	batch := p.db.NewBatch()
	defer func() { err = errors.Join(err, batch.Close()) }()
	value := binary.BigEndian.AppendUint64(nil, uint64(cutoff))
	if err := batch.Set(cutoffKey, value, nil); err != nil {
		return err
	}
	if err := batch.DeleteRange(history.CommitInfoKey(0), history.CommitInfoKey(cutoff), nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}

// oldestKept is the oldest height the settings keep: the tip and KeepRecent
// heights below it. It returns 0 when everything is kept.
func oldestKept(opts pruningtypes.PruningOptions, tip int64) int64 {
	if opts.Strategy == pruningtypes.PruningNothing || tip <= 0 ||
		opts.KeepRecent >= uint64(tip) {
		return 0
	}
	return tip - int64(opts.KeepRecent)
}

// deleteThrough deletes all history at heights up to and including cutoff.
// Batches are not synced: a deletion lost in a crash is found again through
// its list entry, which is deleted in the same batch.
func (p *Pruner) deleteThrough(
	ctx context.Context, cutoff int64, rest restFunc,
) (int, error) {
	if cutoff <= 0 {
		return 0, nil
	}
	start := []byte{flat.NSChanged}
	end := binary.BigEndian.AppendUint64([]byte{flat.NSChanged}, uint64(cutoff)+1)
	total := 0
	var reached int64
	for {
		if err := ctx.Err(); err != nil {
			return total, err
		}
		began := time.Now()
		n, first, next, err := p.deleteBatch(start, end)
		total += n
		if err != nil || n == 0 {
			return total, err
		}
		if reached == 0 {
			reached = first - 1
		}
		heights := heightOf(next) - reached
		reached += heights
		start = next
		worked := time.Since(began)
		// Ask again while resting: after a batch that stalled, a whole rest can
		// last long enough for hundreds of blocks to commit.
		for waited := time.Duration(0); ; heights = 0 {
			wait := min(rest(heights, worked)-waited, maxSleep)
			if wait <= 0 {
				break
			}
			select {
			case <-ctx.Done():
				return total, ctx.Err()
			case <-time.After(wait):
			}
			waited += wait
		}
	}
}

// deleteBatch deletes one bounded batch from the list range [start, end). It
// returns the height of its first entry and where the next batch starts.
func (p *Pruner) deleteBatch(start, end []byte) (n int, first int64, next []byte, err error) {
	iter, err := p.db.NewIter(&pebble.IterOptions{LowerBound: start, UpperBound: end})
	if err != nil {
		return 0, 0, nil, err
	}
	defer func() { err = errors.Join(err, iter.Close()) }()
	batch := p.db.NewBatch()
	defer func() { err = errors.Join(err, batch.Close()) }()

	for iter.First(); iter.Valid() && batch.Len() < p.batchBytes; iter.Next() {
		historyKey, err := HistoryKeyOf(iter.Key())
		if err != nil {
			return 0, 0, nil, err
		}
		if err := batch.Delete(historyKey, nil); err != nil {
			return 0, 0, nil, err
		}
		// Not one range deletion for the batch: that would also cover entries
		// that history backfill adds after iter was opened, and leave their
		// reverse records behind for good.
		if err := batch.Delete(iter.Key(), nil); err != nil {
			return 0, 0, nil, err
		}
		if n == 0 {
			first = heightOf(iter.Key())
		}
		next = append(append(next[:0], iter.Key()...), 0)
		n++
	}
	if err := iter.Error(); err != nil || n == 0 {
		return 0, 0, nil, err
	}
	if p.beforeBatchCommit != nil {
		p.beforeBatchCommit()
	}
	if err := batch.Commit(pebble.NoSync); err != nil {
		return 0, 0, nil, err
	}
	return n, first, next, nil
}

// HistoryKeyOf maps a changed-key list entry to its reverse record.
func HistoryKeyOf(changedKey []byte) ([]byte, error) {
	if len(changedKey) < 9 || changedKey[0] != flat.NSChanged {
		return nil, fmt.Errorf("%w: changed key %x", flat.ErrCorrupt, changedKey)
	}
	store, key, err := flat.CutEscaped(changedKey[9:])
	if err != nil {
		return nil, fmt.Errorf("%w: changed key %x", err, changedKey)
	}
	return flat.HistoryKey(string(store), key, heightOf(changedKey)), nil
}

// heightOf reads the height of a list entry that HistoryKeyOf has accepted.
func heightOf(changedKey []byte) int64 {
	return int64(binary.BigEndian.Uint64(changedKey[1:9]))
}

// Close stops a background pass after its current batch and waits for it. Call
// it before closing the database.
func (p *Pruner) Close() {
	p.mu.Lock()
	p.cancel()
	p.mu.Unlock()
	p.wg.Wait()
}
