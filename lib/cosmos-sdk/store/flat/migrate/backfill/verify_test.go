package backfill

import (
	"bytes"
	"context"
	"io"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
)

func TestVerifyRange(t *testing.T) {
	c := newChain(t, 1)
	c.block(func(st state) { c.set(st, "bank", "a", "before") })
	c.block(func(st state) {
		c.set(st, "bank", "a", "after")
		c.set(st, "wasm", "b", "new")
	})
	c.block(func(state) {})
	c.block(func(st state) { c.delete(st, "bank", "a") })
	for name, key := range map[string][]byte{
		"lost reverse":  flat.HistoryKey("bank", []byte("a"), 2),
		"wrong reverse": flat.HistoryKey("wasm", []byte("b"), 2),
		"lost index":    flat.ChangedKey(4, "bank", []byte("a")),
		"extra index":   flat.ChangedKey(4, "bank", []byte("z")),
		"unchanged":     history.CommitInfoKey(2),
	} {
		t.Run(name, func(t *testing.T) {
			db := newDest(t, c.tip())
			check := func(ctx context.Context) error {
				return VerifyRange(ctx, db, c.db, nil, 1, c.tip())
			}
			require.Error(t, check(t.Context()), "unpublished")
			require.NoError(t, Run(t.Context(), Config{Dest: db, Source: c.db}))
			require.NoError(t, check(t.Context()))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			require.ErrorIs(t, check(ctx), context.Canceled)
			if name == "extra index" || name == "wrong reverse" {
				require.NoError(t, db.Set(key, []byte("wrong"), pebble.Sync))
			} else {
				require.NoError(t, db.Delete(key, pebble.Sync))
			}
			require.ErrorIs(t, check(t.Context()), ErrMismatch)
			setMeta(t, db, cutoffKey(), c.tip())
			require.NoError(t, check(t.Context()), "expired")
		})
	}
}

func TestPublicationWaitsForReadback(t *testing.T) {
	c := newChain(t, 4)
	c.block(func(st state) { c.set(st, "bank", "a", "before") })
	c.block(func(st state) { c.set(st, "bank", "a", "after") })
	db := newDest(t, 2)
	extra := flat.ChangedKey(2, "wasm", []byte("unexpected"))
	require.NoError(t, db.Set(extra, nil, pebble.Sync))
	published := false
	cfg := Config{Dest: db, Source: c.db, VerifyBeforePublish: true, OnPublish: func(Progress) { published = true }}
	require.ErrorIs(t, Run(t.Context(), cfg), flat.ErrCorrupt)
	require.False(t, published)
	oldest, found, err := Oldest(db)
	require.NoError(t, err)
	require.True(t, found)
	require.EqualValues(t, 2, oldest)
	require.NoError(t, db.Delete(extra, pebble.Sync))
	require.NoError(t, Run(t.Context(), cfg))
	require.True(t, published)
	require.EqualValues(t, 1, c.requireHistory(db, 2))
}

type brokenRange struct{ pebble.Reader }

func (r brokenRange) Get(key []byte) ([]byte, io.Closer, error) {
	if bytes.Equal(key, history.CommitInfoKey(1)) {
		return nil, nil, pebble.ErrCorruption
	}
	return r.Reader.Get(key)
}

type brokenSource struct{}

func (brokenSource) Get([]byte) ([]byte, error) { return nil, pebble.ErrCorruption }

func TestRangeReadError(t *testing.T) {
	c := newChain(t, 1)
	c.block(func(state) {})
	c.block(func(state) {})
	db := newDest(t, c.tip())
	require.NoError(t, Run(t.Context(), Config{Dest: db, Source: c.db}))
	err := VerifyRange(t.Context(), brokenRange{db}, c.db, nil, 1, 2)
	require.ErrorIs(t, err, ErrMismatch)
	require.ErrorIs(t, err, pebble.ErrCorruption)
	err = VerifyRange(t.Context(), db, brokenSource{}, nil, 1, 2)
	require.Error(t, err)
	require.NotErrorIs(t, err, ErrMismatch)
}
