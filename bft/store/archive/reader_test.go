//go:build cgo

package archive

import (
	"bytes"
	"encoding/binary"
	"errors"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

func fillBlocks(t *testing.T, db dbm.DB, count int) {
	t.Helper()
	bs := store.NewBlockStore(db)
	for h := int64(1); h <= int64(count); h++ {
		tx := types.Tx{byte(h)}
		if h == 2 {
			tx = bytes.Repeat(tx, int(types.BlockPartSizeBytes)+1)
		}
		b := types.MakeBlock(h, []types.Tx{tx}, &types.Commit{}, nil)
		b.ChainID = "archive-test"
		b.ProposerAddress = make([]byte, 20)
		b.ValidatorsHash = make([]byte, 32)
		parts, err := b.MakePartSet(types.BlockPartSizeBytes)
		require.NoError(t, err)
		bs.SaveBlock(b, parts, &types.Commit{Height: h})
	}
}

func TestReadBoundary(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 35)
	checkBoundary(t, db)
}

func checkBoundary(t *testing.T, db dbm.DB) {
	t.Helper()
	ref := store.NewBlockStore(db)
	frames := make(map[int64][]byte)
	for _, start := range []int64{2, 34} {
		last := min(start+FrameHeights-1, 34)
		data, err := EncodeFrame(db, start, last)
		require.NoError(t, err)
		require.NoError(t, VerifyFrame(db, "archive-test", start, last, data))
		frames[start] = data
	}
	var loads []int64
	reader, err := NewReader(db, 2, 34, func(start int64) ([]byte, error) {
		loads = append(loads, start)
		return frames[start], nil
	})
	require.NoError(t, err)
	bs, err := store.OpenBlockStore(reader)
	require.NoError(t, err)
	for h := int64(1); h <= 35; h++ {
		want := ref.LoadBlock(h)
		got, err := bs.ReadBlock(h)
		require.NoError(t, err)
		require.Equal(t, want.Hash(), got.Hash())
		require.Equal(t, want.Txs, got.Txs)
		require.Equal(t, want.Hash(), bs.LoadBlockByHash(want.Hash()).Hash())
	}
	require.Equal(t, []int64{2, 34}, loads)
	require.Equal(t, ref.LoadBlockPart(2, 1), bs.LoadBlockPart(2, 1))
	require.Nil(t, bs.LoadBlockPart(2, 2))
	require.Nil(t, bs.LoadBlock(36))
}

func TestFrameErrors(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 2)
	frame, err := EncodeFrame(db, 1, 2)
	require.NoError(t, err)
	for _, bad := range [][]byte{nil, frame[:headerSize], frame[:len(frame)-1]} {
		require.Error(t, VerifyFrame(db, "archive-test", 1, 2, bad))
	}
	require.Error(t, VerifyFrame(db, "archive-test", 1, 1, frame))
	require.Error(t, VerifyFrame(db, "archive-test", 2, 2, frame))
	bad := bytes.Clone(frame)
	bad[4] ^= 1
	require.Error(t, VerifyFrame(db, "archive-test", 1, 2, bad))
	binary.LittleEndian.PutUint32(bad, MaxDecodedSize+1)
	require.Error(t, VerifyFrame(db, "archive-test", 1, 2, bad))
	_, err = EncodeFrame(db, 1, 33)
	require.Error(t, err)
	require.NoError(t, db.Delete([]byte("P:2:1")))
	require.Error(t, VerifyFrame(db, "archive-test", 1, 2, frame))
	_, err = EncodeFrame(db, 1, 2)
	require.Error(t, err)
}

func TestLoadFailure(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 2)
	failure := errors.New("archive unavailable")
	reader, err := NewReader(db, 1, 1, func(int64) ([]byte, error) { return nil, failure })
	require.NoError(t, err)
	bs := store.NewBlockStore(reader)
	_, err = bs.ReadBlock(1)
	require.ErrorIs(t, err, failure)
	b, err := bs.ReadBlock(2)
	require.NoError(t, err)
	require.Equal(t, int64(2), b.Height)
}

func TestRecentReadBypassesBusyArchive(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 2)
	frame, err := EncodeFrame(db, 1, 1)
	require.NoError(t, err)
	loading, release := make(chan struct{}), make(chan struct{})
	reader, err := NewReader(db, 1, 1, func(int64) ([]byte, error) {
		close(loading)
		<-release
		return frame, nil
	})
	require.NoError(t, err)
	bs := store.NewBlockStore(reader)
	archived := make(chan error, 1)
	go func() {
		_, err := bs.ReadBlock(1)
		archived <- err
	}()
	select {
	case <-loading:
	case err := <-archived:
		t.Fatalf("archive read skipped the frame loader: %v", err)
	}
	recent := make(chan *types.Block, 1)
	go func() { recent <- bs.LoadBlock(2) }()
	select {
	case b := <-recent:
		close(release)
		require.NotNil(t, b)
		require.Equal(t, int64(2), b.Height)
	case <-time.After(5 * time.Second):
		close(release)
		t.Error("recent read blocked behind archive load")
	}
	require.NoError(t, <-archived)
}

func TestCommitFrameRouting(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 35)
	// Block 34 carries the canonical commit for 33 in the second frame.
	// The observed record for 33 belongs to the first frame.
	require.NoError(t, db.Set([]byte("C:33"), []byte("canonical")))
	require.NoError(t, db.Set([]byte("SC:33"), []byte("observed")))
	// Zero means the original DB. Start with a fresh cache for every key.
	for key, frame := range map[string]int64{
		"C:0": 0, "SC:1": 0, "C:1": 2, "SC:33": 2, "C:33": 34,
		"SC:34": 34, "C:34": 0, "SC:35": 0, "C:35": 0,
	} {
		var loaded int64
		reader, err := NewReader(db, 2, 34, func(start int64) ([]byte, error) {
			loaded = start
			return EncodeFrame(db, start, min(start+FrameHeights-1, 34))
		})
		require.NoError(t, err)
		want, err := db.Get([]byte(key))
		require.NoError(t, err)
		got, err := reader.Get([]byte(key))
		require.NoError(t, err)
		require.Equal(t, frame, loaded, key)
		require.Equal(t, want, got, key)
	}
}

func TestOptionalCommits(t *testing.T) {
	db := dbm.NewMemDB()
	defer db.Close()
	fillBlocks(t, db, 2)
	require.NoError(t, db.Delete([]byte("C:0")))
	require.NoError(t, db.Delete([]byte("SC:1")))
	require.NoError(t, db.Set([]byte("C:1"), []byte{}))
	frame, err := EncodeFrame(db, 1, 2)
	require.NoError(t, err)
	require.NoError(t, VerifyFrame(db, "archive-test", 1, 2, frame))
	reader, err := NewReader(db, 1, 2, func(int64) ([]byte, error) { return frame, nil })
	require.NoError(t, err)
	for _, key := range []string{"C:0", "SC:1", "C:1", "SC:2", "C:2"} {
		want, err := db.Get([]byte(key))
		require.NoError(t, err)
		got, err := reader.Get([]byte(key))
		require.NoError(t, err)
		require.Equal(t, want, got, key)
	}
	require.NoError(t, db.Set([]byte("SC:1"), []byte{}))
	require.ErrorContains(t, VerifyFrame(db, "archive-test", 1, 2, frame), "source mismatch")
}
