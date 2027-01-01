//go:build cgo

package archive

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/store"
)

func TestConvertResume(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 38)

	// A gap in the second frame must leave the first frame reusable but
	// the entire range invisible to readers.
	key := metaKey(35)
	meta, err := db.Get(key)
	require.NoError(t, err)
	require.NoError(t, db.Delete(key))
	require.Error(t, Convert(t.Context(), db, dir, 2, 37))
	_, err = Open(db, dir)
	require.ErrorIs(t, err, os.ErrNotExist)
	initial, err := os.Stat(framePath(dir, 2))
	require.NoError(t, err)

	require.NoError(t, db.Set(key, meta))
	require.NoError(t, os.WriteFile(filepath.Join(dir, ".archive-unfinished"), []byte("partial"), 0o600))
	require.NoError(t, Convert(t.Context(), db, dir, 2, 37))
	require.NoError(t, Convert(t.Context(), db, dir, 2, 37))
	resumed, err := os.Stat(framePath(dir, 2))
	require.NoError(t, err)
	require.True(t, os.SameFile(initial, resumed))

	reader, err := Open(db, dir)
	require.NoError(t, err)
	source := store.NewBlockStore(db)
	archived := store.NewBlockStore(reader)
	for h := int64(1); h <= 38; h++ {
		want, err := source.ReadBlock(h)
		require.NoError(t, err)
		require.NotNil(t, want)
		got, err := archived.ReadBlock(h)
		require.NoError(t, err)
		require.Equal(t, want, got)
	}
}

func TestConvertRejectsChangedArchive(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 4)
	require.NoError(t, Convert(t.Context(), db, dir, 1, 3))
	require.Error(t, Convert(t.Context(), db, dir, 2, 4))
	require.NoFileExists(t, framePath(dir, 2))
	reader, err := Open(db, dir)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(framePath(dir, 1), []byte("damaged"), 0o600))
	_, err = reader.Get(metaKey(2))
	require.ErrorContains(t, err, "checksum")
	require.Error(t, Convert(t.Context(), db, dir, 1, 3))
}

func TestOpenRejectsDifferentChain(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 1)
	require.NoError(t, Convert(t.Context(), db, dir, 1, 1))
	raw, err := db.Get(metaKey(1))
	require.NoError(t, err)
	meta, err := parseMeta(raw, 1)
	require.NoError(t, err)
	meta.Header.ChainID = "different-chain"
	changed, err := meta.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(metaKey(1), changed))
	_, err = Open(db, dir)
	require.Error(t, err)
	require.Error(t, Convert(t.Context(), db, dir, 1, 1))
}

func TestConvertRejectsInvalidRequests(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, Convert(ctx, db, dir, 1, 2), context.Canceled)
	for _, span := range [][2]int64{{0, 1}, {2, 1}, {1, maxFrames*FrameHeights + 1}} {
		require.ErrorContains(t, Convert(t.Context(), db, dir, span[0], span[1]), "invalid archive range")
	}
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestPublishedRangeIsImmutable(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 2)
	require.NoError(t, Convert(t.Context(), db, dir, 1, 2))
	require.ErrorIs(t, publish(filepath.Join(dir, manifestFile), []byte("replace")), os.ErrExist)
	reader, err := Open(db, dir)
	require.NoError(t, err)

	// An oversized file must fail before allocating the claimed payload.
	name := framePath(dir, 1)
	require.NoError(t, os.Truncate(name, MaxEncodedSize+1))
	_, err = reader.Get(metaKey(1))
	require.ErrorContains(t, err, "invalid archive file")

	// A missing published frame must be reported, never silently recreated.
	require.NoError(t, os.Remove(name))
	require.ErrorIs(t, Convert(t.Context(), db, dir, 1, 2), os.ErrNotExist)
	require.NoFileExists(t, name)
}

func TestRejectPreviousFormat(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 1)
	require.NoError(t, Convert(t.Context(), db, dir, 1, 1))
	path := filepath.Join(dir, manifestFile)
	body, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Contains(t, string(body), `"version":2`)
	old := bytes.Replace(body, []byte(`"version":2`), []byte(`"version":1`), 1)
	require.NoError(t, os.WriteFile(path, old, 0600))
	_, err = Open(db, dir)
	require.ErrorContains(t, err, "unsupported archive version 1")
	require.Error(t, Convert(t.Context(), db, dir, 1, 1))
}

func TestOpenRejectsDifferentObservedCommit(t *testing.T) {
	dir := t.TempDir()
	a, b := dbm.NewMemDB(), dbm.NewMemDB()
	defer a.Close()
	defer b.Close()
	fillBlocks(t, a, 35)
	fillBlocks(t, b, 35)
	require.NoError(t, Convert(t.Context(), a, dir, 1, 35))
	// Block hashes match, but the second replica lacks one observation.
	require.NoError(t, b.Delete([]byte("SC:34")))
	_, err := Open(b, dir)
	require.ErrorContains(t, err, "source mismatch for SC:34")
}

func TestConvertRejectsInteriorChainMismatch(t *testing.T) {
	dir := t.TempDir()
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 3)
	raw, err := db.Get(metaKey(2))
	require.NoError(t, err)
	meta, err := parseMeta(raw, 2)
	require.NoError(t, err)
	meta.Header.ChainID = "other"
	changed, err := meta.Marshal()
	require.NoError(t, err)
	require.NoError(t, db.Set(metaKey(2), changed))
	require.ErrorContains(t, Convert(t.Context(), db, dir, 1, 3), "unexpected chain ID at H:2")
	require.NoFileExists(t, filepath.Join(dir, manifestFile))
}
