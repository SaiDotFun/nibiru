//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestIndependentRepairCopy(t *testing.T) {
	logger := log.NewNopLogger()
	n := newNode(t)
	n.blocks(5)
	first, fourth := n.stateAt(1), n.stateAt(4)
	require.NoError(t, n.db.Close())
	n.switchDirect()
	open := func(dir string) (*pebble.DB, func()) {
		db, err := OpenStore(dir, false, logger)
		require.NoError(t, err)
		require.NoError(t, WaitForLiveCheck(t.Context(), db))
		option, err := StoreOption(db, logger)
		require.NoError(t, err)
		n.app = app.NewNibiruApp(logger, db, nil, true, sims.EmptyAppOptions{}, option)
		closeStore, err := CloseStore(n.app)
		require.NoError(t, err)
		return db.(pebbleBacked).DB(), func() {
			require.NoError(t, closeStore())
			require.NoError(t, db.Close())
		}
	}
	raw, closeStore := open(n.dir)
	n.blocks(2)
	old := openOldDB(t, n.dir)
	worker := newHistoryWorker(n.dir)
	worker.source = old
	worker.snapshots.Store(newSnapshotGate(nil))
	reads, err := router.NewStore(n.app.CommitMultiStore().(*multi.Store), raw, old, logger)
	require.NoError(t, err)
	index := historyStore{Store: reads, db: withFrozen{raw: raw, frozen: old, worker: worker}, logger: logger}
	require.NoError(t, index.checkImport(t.Context(), old))
	c, err := index.newCleanup(5, nil)
	require.NoError(t, err)
	ok, err := c.compared()
	require.NoError(t, err)
	require.True(t, ok)
	id, live := n.app.LastCommitID(), n.stateAt(7)
	copyDir := t.TempDir()
	path := filepath.Join(copyDir, "flat.db")
	snap := raw.NewSnapshot()
	n.blocks(1)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, copyRepairState(ctx, snap, filepath.Join(t.TempDir(), "partial"), 0, nil), context.Canceled)
	require.ErrorIs(t, copyRepairState(t.Context(), snap, path, 1<<62, nil), errLowDisk)
	require.NoDirExists(t, path)
	require.NoError(t, copyRepairState(t.Context(), snap, path, 0, nil))
	require.NoError(t, snap.Close())
	require.Error(t, copyRepairState(t.Context(), raw, path, 0, nil), "never overwrite")
	got, err := checkRepairState(t.Context(), path)
	require.NoError(t, err)
	require.Equal(t, id, got)
	s := newChooser(n.dir, logger)
	require.NoError(t, os.Rename(path, s.path(rescueName)))
	// Lose the active store between releases. The backup must not
	// re-advertise the IAVL roots the first release removed.
	// The copy predates indexing. Extend it before dropping the first roots.
	require.NoError(t, backfill.Run(t.Context(), backfill.Config{Source: old, Dest: raw, VerifyBeforePublish: true}))
	held, err := reads.FrozenView(4)
	require.NoError(t, err)
	require.NoError(t, c.release(t.Context(), 3))
	newest, err := iavlprune.NewestRoot(old, 5)
	require.NoError(t, err)
	require.EqualValues(t, 5, newest)
	runtime.KeepAlive(held)
	held = nil
	require.Eventually(t, func() bool {
		runtime.GC()
		drained, err := reads.Retire(3)
		return err == nil && drained
	}, 5*time.Second, 10*time.Millisecond)
	require.NoError(t, c.release(t.Context(), 3))
	newest, err = iavlprune.NewestRoot(old, 5)
	require.NoError(t, err)
	require.EqualValues(t, 3, newest)
	closeStore()
	require.NoError(t, os.Rename(s.path(flatName), filepath.Join(n.dir, "unavailable")))
	rejected := errors.New("next header differs")
	require.ErrorIs(t, s.restoreRepairState(t.Context(), func(int64, []byte, []byte, func() (tmproto.Header, error)) error {
		return rejected
	}), rejected)
	require.NoDirExists(t, s.path(damagedName))
	selected, err := s.chooseStore(t.Context(), 0, nil, &upgrades.Upgrade{}, func(first int64, before, hash []byte, parent func() (tmproto.Header, error)) error {
		require.Nil(t, parent)
		require.Nil(t, before)
		require.Equal(t, id.Version+1, first)
		require.Equal(t, id.Hash, hash)
		return nil
	})
	require.NoError(t, err)
	require.True(t, selected)
	require.DirExists(t, s.path(damagedName))
	copied, stop := open(n.dir)
	require.Equal(t, id, n.app.LastCommitID())
	routed, err := router.NewStore(multi.NewStore(copied, logger), copied, old, logger)
	require.NoError(t, err)
	require.EqualValues(t, 3, routed.Newest())
	require.Equal(t, fourth, n.stateAt(4))
	require.Equal(t, first, n.stateAt(1))
	require.Equal(t, live, n.stateAt(7))
	guard := cleanup{raw: copied, store: routed, source: old, logger: logger, last: 5, worker: newHistoryWorker(n.dir)}
	require.NoError(t, guard.ensureCopy(t.Context()))
	key := history.CommitInfoKey(id.Version)
	info, closer, err := copied.Get(key)
	require.NoError(t, err)
	require.NoError(t, copied.Delete(key, pebble.Sync))
	guard.worker = newHistoryWorker(n.dir)
	require.NoError(t, guard.ensureCopy(t.Context()), "the receipt survives commit-info pruning")
	require.NoError(t, copied.Set(repairAnchor, []byte("other copy"), pebble.Sync))
	require.ErrorContains(t, checkExistingCopy(t.Context(), s.path(rescueName), copied, routed.Store, 5), "verified height or hash")
	require.NoError(t, copied.Set(key, info, pebble.Sync))
	require.NoError(t, closer.Close())

	// IAVL heights are already released, and the copy is damaged. The next
	// header still replaces it, with the history that IAVL no longer has.
	require.NotEqual(t, guard.last, routed.Newest())
	spoil := func(key []byte) {
		bad, err := pebble.Open(s.path(rescueName), &pebble.Options{ErrorIfNotExists: true})
		require.NoError(t, err)
		require.NoError(t, bad.Set(key, []byte("bad"), pebble.Sync))
		require.NoError(t, bad.Close())
	}
	spoil(flat.LiveKey("bank", []byte("unexpected")))
	_, err = checkRepairState(t.Context(), s.path(rescueName))
	require.ErrorIs(t, err, flat.ErrCorrupt)
	guard.worker = newHistoryWorker(n.dir)
	replace := func() {
		done := make(chan error, 1)
		go func() { done <- guard.ensureCopy(t.Context()) }()
		var err error
		require.Eventually(t, func() bool {
			guard.worker.repair.offer(copied, tmproto.Header{Height: id.Version + 1, AppHash: id.Hash})
			select {
			case err = <-done:
				return true
			default:
				return false
			}
		}, 30*time.Second, 10*time.Millisecond)
		require.NoError(t, err)
	}
	replace()
	require.NoError(t, checkExistingCopy(t.Context(), s.path(rescueName), copied, routed.Store, 5))
	require.NoError(t, guard.protectRange(t.Context(), 3, 3), "the new copy has the released heights")
	require.DirExists(t, filepath.Join(n.dir, "flat-recovery-rejected-last.tmp", "flat.db"))

	// Only a history record of the copy is wrong. Its live state still passes,
	// so the range check has to reject it.
	it, err := copied.NewIter(&pebble.IterOptions{LowerBound: []byte{flat.NSHistory}, UpperBound: []byte{flat.NSHistory + 1}})
	require.NoError(t, err)
	var reverse []byte
	for ok := it.First(); ok; ok = it.Next() {
		k := it.Key()
		if h := binary.BigEndian.Uint64(k[len(k)-8:]); h == 2 || h == 3 {
			reverse = bytes.Clone(k)
			break
		}
	}
	require.NoError(t, it.Close())
	require.NotEmpty(t, reverse)
	for _, key := range [][]byte{history.CommitInfoKey(2), reverse} {
		spoil(key)
		require.NoError(t, checkExistingCopy(t.Context(), s.path(rescueName), copied, routed.Store, 5))
		require.ErrorIs(t, guard.protectRange(t.Context(), 1, 3), backfill.ErrMismatch)
		replace()
		require.NoError(t, guard.protectRange(t.Context(), 1, 3))
	}
	require.NoError(t, copied.Set(flat.LiveKey("bank", []byte("unexpected")), []byte("bad"), pebble.Sync))
	stop()
	backupID, err := checkRepairState(t.Context(), s.path(rescueName))
	require.NoError(t, err)
	require.Equal(t, id, backupID)
	_, err = checkRepairState(t.Context(), s.path(flatName))
	require.ErrorIs(t, err, flat.ErrCorrupt)
	require.ErrorContains(t, err, `store "bank"`)

	// A restart without a history worker must also find the changed record.
	active, err := OpenStore(n.dir, false, logger)
	require.NoError(t, err)
	defer active.Close()
	wait, stopWait := context.WithTimeout(t.Context(), 5*time.Second)
	defer stopWait()
	failure := WaitForLiveCheck(wait, active)
	require.True(t, CanRepair(failure))
	require.ErrorIs(t, failure, flat.ErrCorrupt)
	require.True(t, workerFor(active).blocked.Load())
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
	opt, err := StoreOption(db, logger)
	require.NoError(t, err)
	app := baseapp.NewBaseApp(t.Name(), logger, dbm.NewMemDB(), nil, opt)
	peer := app.CommitMultiStore().(*joinedStore)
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
		require.NoDirExists(t, newChooser(dir, logger).path(rescueName))
		return
	}
	block(3)
	tip := block(4)
	select {
	case <-w.done:
	case <-time.After(10 * time.Second):
		t.Fatal("backup did not finish")
	}
	s := newChooser(dir, logger)
	// A matching receipt alone cannot authorize an older recovery base.
	require.ErrorContains(t, checkExistingCopy(t.Context(), s.path(rescueName), peer.db.DB(), peer.Store, second.Version), "must follow")
	require.NoError(t, checkExistingCopy(t.Context(), s.path(rescueName), peer.db.DB(), peer.Store, second.Version-1))
	require.NoError(t, peer.Close())
	require.NoError(t, db.Close())
	got, err := checkRepairState(t.Context(), s.path(rescueName))
	require.NoError(t, err)
	require.Equal(t, second, got)
	choose := func(allow bool) {
		called := false
		flat, err := s.chooseStore(t.Context(), 0, nil, &upgrades.Upgrade{}, func(first int64, before, hash []byte, parent func() (tmproto.Header, error)) error {
			require.Nil(t, parent)
			called = true
			require.Equal(t, second.Version+1, first)
			require.Nil(t, before)
			require.Equal(t, second.Hash, hash)
			return nil
		})
		require.NoError(t, err)
		require.True(t, flat)
		require.Equal(t, allow, called)
	}
	choose(false)
	got, err = checkRepairState(t.Context(), s.path(flatName))
	require.NoError(t, err)
	require.Equal(t, tip, got)
	require.NoError(t, os.Rename(s.path(flatName), filepath.Join(dir, "lost")))
	choose(true)
	got, err = checkRepairState(t.Context(), s.path(flatName))
	require.NoError(t, err)
	require.Equal(t, second, got)
	require.NoDirExists(t, s.path("application"))
}
