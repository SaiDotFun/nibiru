package capture

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/cockroachdb/pebble"
	gogotypes "github.com/cosmos/gogoproto/types"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// ErrGap means that nothing shows that the copy equals the source: the check was
// not started, a node rolled back, a height was pruned before its turn, or the
// whole state was not compared since. Call Start, and Whole after a comparison.
var ErrGap = errors.New("capture: the copy must be compared with the whole IAVL state again")

// maxKeys is how many keys a difference names per store.
const maxKeys = 10

// BlockCheck compares what each block changed in a flat copy with what it
// changed in the IAVL source. The two are equal at a height if they were equal
// at an earlier one, by live.Compare, and every block since then changed the
// same records. The hashes of the copy cannot show a write that the capture
// missed, because they are computed from what it caught.
//
// A comparison of the whole state takes longer than a pruning node keeps a
// height. So call Start first and Advance after every block, compare a
// checkpoint of the source at any later height meanwhile, and then call Whole.
//
// It only reads the source, and is meant to run beside a node that commits. It
// has to stay within the heights that the source keeps. Use it from one
// goroutine.
type BlockCheck struct {
	source backfill.Source
	copied *pebble.DB
	differ *backfill.Differ
}

// NewBlockCheck uses limiter, if set, for reads of the source.
func NewBlockCheck(source backfill.Source, copied *pebble.DB, limiter *rate.Limiter) (*BlockCheck, error) {
	differ, err := backfill.NewDiffer(source, limiter)
	return &BlockCheck{source: source, copied: copied, differ: differ}, err
}

// compared is what was compared, stored in the copy so that it goes when the
// copy does. The hashes tell whether both databases still hold that commit.
type compared struct {
	From   int64  `json:"from"`   // every block after it was compared
	Whole  int64  `json:"whole"`  // the whole state was compared here, or 0
	Height int64  `json:"height"` // the last compared block
	Source []byte `json:"source"`
	Copy   []byte `json:"copy"`
}

func comparedKey() []byte { return flat.MetaKey("compare/blocks") }

// Start begins the comparison with the block after height, and forgets an
// earlier one.
func (c *BlockCheck) Start(height int64) error {
	return c.save(compared{From: height, Height: height}, pebble.Sync)
}

// Whole records that live.Compare found the copy equal to the source at height.
// The blocks from Start through height must have been compared before.
// Call it in the process that ran the comparison: a rollback, which needs a
// stopped node, could have replaced that height since.
func (c *BlockCheck) Whole(height int64) error {
	mark, err := c.load()
	if err != nil {
		return err
	}
	if height < mark.From || height > mark.Height {
		return fmt.Errorf("%w: the whole state was compared at %d, single blocks from %d to %d",
			ErrGap, height, mark.From, mark.Height)
	}
	mark.Whole = height
	return c.save(mark, pebble.Sync)
}

// Ready returns nil if the copy is shown to equal the source at height. Without
// it a node must not switch to the copy.
func (c *BlockCheck) Ready(height int64) error {
	mark, err := c.load()
	if err != nil {
		return err
	}
	if mark.Whole == 0 {
		return fmt.Errorf("%w: only blocks %d to %d were compared", ErrGap, mark.From+1, mark.Height)
	}
	if mark.Height != height {
		return fmt.Errorf("%w: compared through height %d, not %d", ErrGap, mark.Height, height)
	}
	return nil
}

func (c *BlockCheck) save(mark compared, sync *pebble.WriteOptions) (err error) {
	if mark.Source, mark.Copy, err = c.commits(mark.Height); err != nil {
		return err
	}
	raw, err := json.Marshal(mark)
	if err != nil {
		return err
	}
	return c.copied.Set(comparedKey(), raw, sync)
}

// commits returns the hashes of both commits at height, or ErrGap.
func (c *BlockCheck) commits(height int64) (source, copied []byte, err error) {
	// A rollback of the source leaves the commit info above its new height.
	latest, err := c.source.Get([]byte("s/latest"))
	if err != nil {
		return nil, nil, err
	}
	var tip int64
	if err := gogotypes.StdInt64Unmarshal(&tip, latest); err != nil {
		return nil, nil, fmt.Errorf("latest height of the source: %w", err)
	}
	if source, err = c.source.Get(fmt.Appendf(nil, "s/%d", height)); err != nil {
		return nil, nil, err
	}
	if copied, err = c.get(history.CommitInfoKey(height)); err != nil {
		return nil, nil, err
	}
	if height > tip || source == nil || copied == nil {
		return nil, nil, fmt.Errorf("%w: height %d is not in both databases", ErrGap, height)
	}
	if source, err = commitHash(source); err != nil {
		return nil, nil, err
	}
	copied, err = commitHash(copied)
	return source, copied, err
}

func commitHash(raw []byte) ([]byte, error) {
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("commit info: %w", err)
	}
	return info.Hash(), nil
}

func (c *BlockCheck) get(key []byte) ([]byte, error) {
	value, closer, err := c.copied.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	return bytes.Clone(value), closer.Close()
}

// Height returns the last compared block, also after a restart. It returns
// ErrGap if either database no longer holds that commit, as after a rollback.
func (c *BlockCheck) Height() (int64, error) {
	mark, err := c.load()
	return mark.Height, err
}

func (c *BlockCheck) load() (mark compared, err error) {
	raw, err := c.get(comparedKey())
	if err != nil {
		return mark, err
	}
	if raw == nil {
		return mark, fmt.Errorf("%w: it was not started", ErrGap)
	}
	if err := json.Unmarshal(raw, &mark); err != nil {
		return mark, fmt.Errorf("last compared height: %w", err)
	}
	source, copied, err := c.commits(mark.Height)
	if err != nil {
		return compared{}, err
	}
	if !bytes.Equal(source, mark.Source) || !bytes.Equal(copied, mark.Copy) {
		return compared{}, fmt.Errorf("%w: height %d was committed again", ErrGap, mark.Height)
	}
	return mark, nil
}

// Advance compares every block after Height through to, which the copy must have
// reached. It returns a *live.Difference for the first block that changed other
// records in the copy, and ErrGap if it cannot compare a block any more. Height
// then stays at the block before.
func (c *BlockCheck) Advance(ctx context.Context, to int64) error {
	mark, err := c.load()
	if err != nil {
		return err
	}
	for mark.Height < to {
		if err := c.compare(ctx, mark.Height+1); err != nil {
			return err
		}
		mark.Height++
		if err := c.save(mark, pebble.NoSync); err != nil {
			return err
		}
	}
	return nil
}

func (c *BlockCheck) compare(ctx context.Context, height int64) (err error) {
	// The reader pins the block's records against pruning of the copy.
	reader, err := history.NewReader(c.copied, height)
	if err == nil {
		defer func() { err = errors.Join(err, reader.Close()) }()
	}
	var delta flat.Delta
	if err == nil {
		delta, err = reader.Delta()
	}
	if errors.Is(err, flat.ErrPruned) {
		return fmt.Errorf("%w: height %d of the copy: %w", ErrGap, height, err)
	} else if err != nil {
		return err
	}
	type record struct{ store, key string }
	copied := map[record]flat.Change{}
	for _, store := range delta.Stores {
		for _, change := range store.Changes {
			copied[record{store.Store, string(change.Key)}] = change
		}
	}

	different := map[string][]live.KeyDifference{}
	err = c.differ.Changes(ctx, height, func(store string, key []byte, _, after flat.Value) error {
		at := record{store, string(key)}
		change, changed := copied[at]
		delete(copied, at)
		if changed && equal(change.New, after) {
			return nil
		}
		got := change.New
		if !changed {
			var err error
			if got, err = reader.Get(store, key); err != nil {
				return err
			}
		}
		different[store] = append(different[store], live.KeyDifference{
			Key:    bytes.Clone(key),
			Source: flat.Value{Present: after.Present, Bytes: bytes.Clone(after.Bytes)},
			Copy:   got,
		})
		return nil
	})
	switch {
	case errors.Is(err, backfill.ErrSourcePruned):
		return fmt.Errorf("%w: height %d of the source: %w", ErrGap, height, err)
	case errors.Is(err, flat.ErrCorrupt):
		// Not wrapped: a caller would take the copy for the damaged side.
		return fmt.Errorf("compare height %d with the source: %v", height, err)
	case err != nil:
		return err
	}
	for at, change := range copied { // changed in the copy alone
		different[at.store] = append(different[at.store],
			live.KeyDifference{Key: change.Key, Source: change.Old, Copy: change.New})
	}
	if len(different) == 0 {
		return nil
	}
	out := &live.Difference{Height: height}
	for store, keys := range different {
		slices.SortFunc(keys, func(a, b live.KeyDifference) int { return bytes.Compare(a.Key, b.Key) })
		out.Stores = append(out.Stores, live.StoreDifference{
			Store: store, Reason: "the changes of this block differ", Keys: keys[:min(len(keys), maxKeys)],
		})
	}
	slices.SortFunc(out.Stores, func(a, b live.StoreDifference) int { return strings.Compare(a.Store, b.Store) })
	return out
}

func equal(a, b flat.Value) bool { return a.Present == b.Present && bytes.Equal(a.Bytes, b.Bytes) }
