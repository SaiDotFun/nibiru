//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

func openRaw(t *testing.T, dir string) *pebble.DB {
	t.Helper()
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	return db
}

func TestCopyRequiresCoveredReverseRecords(t *testing.T) {
	db := openRaw(t, t.TempDir())
	put := func(key []byte, h uint64) {
		require.NoError(t, db.Set(key, binary.BigEndian.AppendUint64(nil, h), pebble.Sync))
	}
	put(history.LatestKey(), 7)
	put(backfill.OldestKey(), 4)
	key := []byte("a")
	for _, h := range []int64{4, 5} {
		require.NoError(t, db.Set(flat.ChangedKey(h, "bank", key), nil, pebble.Sync))
	}
	snap := db.NewSnapshot()
	defer snap.Close()
	require.NoError(t, db.Set(flat.HistoryKey("bank", key, 5), flat.EncodeValue(flat.Value{}), pebble.Sync))
	copyView := func(r pebble.Reader) error {
		return copyRepairState(t.Context(), r, filepath.Join(t.TempDir(), "flat.db"), 0, nil)
	}
	require.ErrorContains(t, copyView(snap), "missing reverse record at height 5")
	require.NoError(t, copyView(db), "the oldest height has no predecessor in the copy")
}

func TestRepairScratch(t *testing.T) {
	dir := t.TempDir()
	path, err := repairScratch(dir, "flat-save")
	require.NoError(t, err)
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(path, "partial"), nil, 0600))
	again, err := repairScratch(dir, "flat-save")
	require.NoError(t, err)
	require.Equal(t, path, again)
	require.NoDirExists(t, path)
	other := filepath.Join(dir, "flat-restore.tmp", "flat.db")
	require.NoError(t, os.MkdirAll(other, 0700))
	_, err = repairScratch(dir, "flat-restore")
	require.Error(t, err)
	require.DirExists(t, other)
}

func TestWaitForLiveCheck(t *testing.T) {
	w := newHistoryWorker(t.TempDir())
	db := withFrozen{worker: w}
	require.NoError(t, WaitForLiveCheck(t.Context(), db))
	w.liveDone = make(chan struct{})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, WaitForLiveCheck(ctx, db), context.Canceled)
	close(w.liveDone)
	require.NoError(t, WaitForLiveCheck(t.Context(), db))
	w.reject(flat.ErrCorrupt)
	require.ErrorIs(t, WaitForLiveCheck(t.Context(), db), flat.ErrCorrupt)
}

func TestJoinedRepairCopy(t *testing.T) { testJoinedRepairCopy(t, false) }

func TestLiveDamageDuringCopy(t *testing.T) { testJoinedRepairCopy(t, true) }

func testJoinedRepairCopy(t *testing.T, damage bool) {
	logger := log.NewNopLogger()
	key := types.NewKVStoreKey("bank")
	stamp := time.Unix(1800000000, 0).UTC()
	src, err := pebble.Open(t.TempDir(), &pebble.Options{})
	require.NoError(t, err)
	source := multi.NewStore(src, logger)
	source.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	require.NoError(t, source.LoadLatestVersion())
	source.GetKVStore(key).Set([]byte("a"), []byte("first"))
	source.SetCommitHeader(tmproto.Header{Height: 1, Time: stamp})
	id := source.Commit()
	var stream bytes.Buffer
	require.NoError(t, source.Snapshot(1, protoio.NewDelimitedWriter(&stream)))
	require.NoError(t, source.Close())
	require.NoError(t, src.Close())

	dir := t.TempDir()
	db, err := OpenStore(dir, true, logger)
	require.NoError(t, err)
	active := db.(activeStore)
	peer := &joinedStore{Store: multi.NewStore(active.DB(), logger), db: active, logger: logger}
	peer.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	require.NoError(t, peer.LoadLatestVersion())
	peer.SetSnapshotHeader(1, id.Hash, stamp)
	_, err = peer.RestoreVerified(1, id.Hash, t.TempDir(), protoio.NewDelimitedReader(&stream, 1<<20))
	require.NoError(t, err)
	require.NoError(t, peer.FinishRestore())
	require.EqualValues(t, 2, peer.ReplayBaseHeight())
	block := func(h int64) types.CommitID {
		peer.GetKVStore(key).Set([]byte("a"), []byte{byte(h)})
		peer.SetCommitHeader(tmproto.Header{Height: h, Time: stamp.Add(time.Duration(h) * time.Second), AppHash: peer.LastCommitID().Hash})
		return peer.Commit()
	}
	second := block(2)
	w := peer.db.worker
	require.Eventually(t, func() bool { return w.repair.request.Load() != nil }, 5*time.Second, time.Millisecond)
	if damage {
		defer func() {
			require.NoError(t, peer.Close())
			require.NoError(t, db.Close())
		}()
		raw := peer.db.DB()
		// A bad offer alone must not stop a healthy live store.
		first := w.repair.request.Load()
		require.Eventually(t, func() bool {
			if w.repair.request.Load() == first {
				w.repair.offer(raw, tmproto.Header{Height: 3, AppHash: []byte("wrong")})
			}
			return w.repair.request.Load() != first
		}, 5*time.Second, time.Millisecond)
		require.Eventually(t, func() bool { return w.repair.request.Load() != nil }, 5*time.Second, time.Millisecond)
		require.False(t, w.blocked.Load())
		require.NoError(t, raw.Delete(flat.LiveKey("bank", []byte("a")), pebble.Sync))
		require.Eventually(t, func() bool {
			w.repair.offer(raw, tmproto.Header{Height: 3, AppHash: second.Hash})
			return w.blocked.Load()
		}, 5*time.Second, time.Millisecond)
		select {
		case err := <-w.failed:
			require.ErrorIs(t, err, flat.ErrCorrupt)
		case <-time.After(5 * time.Second):
			t.Fatal("missing repair signal")
		}
		require.NoDirExists(t, filepath.Join(dir, rescueName+".db"))
		return
	}
	block(3)
	tip := block(4)
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		t.Fatal("backup did not finish")
	}
	s := &Shadow{dataDir: dir, logger: logger}
	// A matching receipt alone cannot authorize an older recovery base.
	require.ErrorContains(t, checkExistingCopy(t.Context(), s.path(rescueName), peer.db.DB(), peer.Store, second.Version), "must follow")
	require.NoError(t, checkExistingCopy(t.Context(), s.path(rescueName), peer.db.DB(), peer.Store, second.Version-1))
	require.NoError(t, peer.Close())
	require.NoError(t, db.Close())
	got, err := checkRepairState(t.Context(), s.path(rescueName))
	require.NoError(t, err)
	require.Equal(t, second, got)
	got, err = checkRepairState(t.Context(), s.path(flatName))
	require.NoError(t, err)
	require.Equal(t, tip, got)
	require.NoError(t, os.Rename(s.path(flatName), filepath.Join(dir, "lost")))
	require.Error(t, s.restoreRepairState(t.Context(), nil))
	require.NoDirExists(t, s.path(flatName))
	rejected := errors.New("header does not match")
	require.ErrorIs(t, s.restoreRepairState(t.Context(), func(int64, []byte, []byte) error { return rejected }), rejected)
	require.NoDirExists(t, s.path(flatName))
	require.NoError(t, s.restoreRepairState(t.Context(), func(first int64, before, hash []byte) error {
		require.Equal(t, second.Version+1, first)
		require.Nil(t, before)
		require.Equal(t, second.Hash, hash)
		return nil
	}))
	got, err = checkRepairState(t.Context(), s.path(flatName))
	require.NoError(t, err)
	require.Equal(t, second, got)
	require.NoDirExists(t, s.path("application"))
}
