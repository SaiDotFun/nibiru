package backfill

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	"golang.org/x/time/rate"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
)

// ErrMismatch identifies bad flat records, separately from a failed source read.
var ErrMismatch = fmt.Errorf("%w: indexed range differs", flat.ErrCorrupt)

// Only damage on the destination side can invalidate published coverage.
func flatReadError(err error) error {
	if pebble.IsCorruptionError(err) {
		return errors.Join(ErrMismatch, err)
	}
	return err
}

// VerifyRange checks the published reverse transitions (keep, newest] against
// IAVL before retiring their roots. Both indexes and the commit info must agree,
// including blocks that changed nothing. The caller pins one flat snapshot.
func VerifyRange(ctx context.Context, db pebble.Reader, src Source, limiter *rate.Limiter, keep, newest int64) (err error) {
	oldest, found, err := Oldest(db)
	if err != nil {
		return err
	}
	if !found || oldest < 1 || keep < oldest {
		return fmt.Errorf("backfill: unpublished range starting at %d", keep)
	}
	return verifyTransitions(ctx, db, src, limiter, keep, newest)
}

func verifyTransitions(ctx context.Context, db pebble.Reader, src Source, limiter *rate.Limiter, keep, newest int64) (err error) {
	cutoff, _, err := metaHeight(db, cutoffKey())
	if err != nil {
		return err
	}
	keep = max(keep, cutoff)
	if keep >= newest {
		return ctx.Err()
	}
	r, err := newReader(src, limiter)
	if err != nil {
		return err
	}
	prefix := func(h int64) []byte {
		return binary.BigEndian.AppendUint64([]byte{flat.NSChanged}, uint64(h))
	}
	it, err := db.NewIter(&pebble.IterOptions{LowerBound: prefix(keep + 1), UpperBound: prefix(newest + 1)})
	if err != nil {
		return flatReadError(err)
	}
	defer func() { err = errors.Join(err, flatReadError(it.Close())) }()
	check := func(key, want []byte) error {
		if err := r.wait(ctx); err != nil {
			return err
		}
		got, closer, err := db.Get(key)
		if errors.Is(err, pebble.ErrNotFound) {
			return fmt.Errorf("%w: missing %X", ErrMismatch, key)
		}
		if err != nil {
			return fmt.Errorf("backfill: read %X: %w", key, flatReadError(err))
		}
		defer closer.Close()
		if !bytes.Equal(got, want) {
			return fmt.Errorf("%w: backfill mismatch at %X", ErrMismatch, key)
		}
		return nil
	}
	older, err := r.commit(ctx, keep)
	if err != nil {
		return err
	}
	it.First()
	for h := keep + 1; h <= newest; h++ {
		if err := check(history.CommitInfoKey(h-1), older.raw); err != nil {
			return err
		}
		newer, err := r.commit(ctx, h)
		if err != nil {
			return err
		}
		err = r.changes(ctx, h, older.roots, newer.roots, func(store string, key []byte, before, _ flat.Value) error {
			if err := it.Error(); err != nil {
				return flatReadError(err)
			}
			if !it.Valid() || !bytes.Equal(it.Key(), flat.ChangedKey(h, store, key)) {
				return fmt.Errorf("%w: changed index mismatch at %d", ErrMismatch, h)
			}
			value, err := it.ValueAndErr()
			if err != nil {
				return flatReadError(err)
			}
			if len(value) != 0 {
				return fmt.Errorf("%w: nonempty changed index at %d", ErrMismatch, h)
			}
			it.Next()
			return check(flat.HistoryKey(store, key, h), flat.EncodeValue(before))
		})
		if err != nil {
			return err
		}
		older = newer
	}
	if err := it.Error(); err != nil {
		return flatReadError(err)
	}
	if it.Valid() {
		return fmt.Errorf("%w: extra changed record at %X", ErrMismatch, it.Key())
	}
	return ctx.Err()
}
