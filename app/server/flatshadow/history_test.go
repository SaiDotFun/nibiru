//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestHistoryRestart(t *testing.T) { testHistoryRestart(t, false, true, false) }
func TestHistoryRejoin(t *testing.T)  { testHistoryRestart(t, true, true, false) }

func TestHistoryDefaultCleanup(t *testing.T) { testHistoryRestart(t, false, false, false) }

func TestHistoryLiveDamage(t *testing.T) { testHistoryRestart(t, false, true, true) }

func testHistoryRestart(t *testing.T, rejoin, public, damage bool) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			engine = backend
			var passed atomic.Bool
			pending, compared, poll, heights := pendingComparison, comparisonPassed, releasePoll, releaseHeights
			t.Cleanup(func() {
				engine = dbm.PebbleDBBackend
				pendingComparison, comparisonPassed, releasePoll, releaseHeights = pending, compared, poll, heights
			})
			releasePoll, releaseHeights = 10*time.Millisecond, 50
			n := newNode(t)
			const last = 135
			n.blocks(last)
			want := n.stateAt(1)
			wantLast, lastHash := n.stateAt(last), n.app.LastCommitID().Hash
			comparisonPassed = func(_ pebble.Reader, height int64, hash []byte) (bool, error) {
				if height != last || !bytes.Equal(hash, lastHash) {
					return false, fmt.Errorf("asked about height %d, hash %X", height, hash)
				}
				return passed.Load(), nil
			}
			require.NoError(t, n.db.Close())
			n.switchDirect()
			logger := log.NewTMJSONLogger(os.Stderr)
			if rejoin {
				old := *n
				old.openDB()
				old.app = app.NewNibiruApp(logger, old.db, nil, true, sims.EmptyAppOptions{})
				old.blocks(1)
				require.NoError(t, old.db.Close())
			}
			budget := 2400
			if !public {
				budget = 0 // omitted in app.toml
			}
			open := func(mode string, more ...func(*baseapp.BaseApp)) (withFrozen, func()) {
				previous := trialHistoryMode
				trialHistoryMode = func() string { return mode }
				defer func() { trialHistoryMode = previous }()
				db, err := OpenStore(n.dir, false, logger)
				require.NoError(t, err)
				both, err := WithHistoryRate(db, n.dir, budget)
				require.NoError(t, err)
				option, err := StoreOption(both, logger)
				require.NoError(t, err)
				n.app = app.NewNibiruApp(logger, both, nil, true, sims.EmptyAppOptions{}, append([]func(*baseapp.BaseApp){option}, more...)...)
				closeStore, err := CloseStore(n.app)
				require.NoError(t, err)
				return both.(withFrozen), func() {
					require.NoError(t, closeStore())
					require.NoError(t, both.Close())
				}
			}
			db, stop := open("interrupt")
			if public {
				require.EqualValues(t, budget, db.worker.rate)
			} else {
				require.EqualValues(t, 500, db.worker.rate)
			}
			require.Nil(t, db.worker.done)
			require.EqualValues(t, last, rootmulti.GetLatestVersion(db.frozen))
			require.Equal(t, want, n.stateAt(1))
			n.blocks(1)
			atU := n.app.LastCommitID()
			require.EqualValues(t, last+1, atU.Version)
			wantU := n.stateAt(last + 1)
			done := db.worker.done
			require.NotNil(t, done)
			require.Eventually(t, func() bool {
				oldest, found, err := backfill.Oldest(db.raw)
				return err == nil && found && oldest == last-64
			}, time.Minute, 10*time.Millisecond)
			n.blocks(2)
			require.Equal(t, done, db.worker.done)
			require.Equal(t, want, n.stateAt(1))
			id := n.app.LastCommitID()
			stop()
			select {
			case <-done:
			default:
				t.Fatal("worker survived close")
			}

			db, stop = open("default")
			require.Equal(t, id, n.app.LastCommitID())
			require.NotNil(t, db.worker.done)
			indexed := func() bool {
				oldest, found, err := backfill.Oldest(db.raw)
				return err == nil && found && oldest == 1
			}
			require.Eventually(t, indexed, time.Minute, 10*time.Millisecond)
			// The index is complete, but the comparison has not passed.
			time.Sleep(10 * releasePoll)
			require.Error(t, db.worker.source.Set([]byte("k"), nil), "still read-only")
			proof := abci.RequestQuery{Path: "/store/bank/key", Data: []byte{2}, Height: last, Prove: true}
			require.Zero(t, n.app.Query(proof).Code)
			stop()
			original, err := OpenFrozen(n.dir)
			require.NoError(t, err)
			tip := int64(last)
			if rejoin {
				tip++
			}
			require.EqualValues(t, tip, rootmulti.GetLatestVersion(original))
			_, err = openSource(original, logger)
			require.NoError(t, err, "flat can still be built from it")
			require.NoError(t, original.Close())

			if rejoin {
				previous, err := repairScratch(n.dir, "flat-recovery-rejected-last")
				require.NoError(t, err)
				require.NoError(t, os.Mkdir(previous, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(previous, "CURRENT"), []byte("previous"), 0600))
				bad := filepath.Join(n.dir, rescueName+".db")
				require.NoError(t, os.Mkdir(bad, 0700))
				require.NoError(t, os.WriteFile(filepath.Join(bad, "CURRENT"), nil, 0600))
			}
			// The fixture is at last+3. Height 140 is its first flat snapshot.
			if public {
				snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
				require.NoError(t, err)
				db, stop = open("default", baseapp.SetSnapshot(snapshotStore, snapshottypes.NewSnapshotOptions(5, 2)))
			} else {
				db, stop = open("default")
			}
			held, err := n.app.CommitMultiStore().(*historyStore).FrozenView(last - 1)
			require.NoError(t, err)
			passed.Store(true)
			n.blocks(1)
			require.NotNil(t, db.worker.snapshots.Load())
			time.Sleep(10 * releasePoll)
			require.EqualValues(t, last, n.app.CommitMultiStore().(*historyStore).Newest(), "no flat snapshot yet")
			if public {
				n.blocks(1)
				require.EqualValues(t, 140, n.app.LastBlockHeight())
			}
			base := n.app.LastCommitID()
			beforeReplay := *n
			require.Eventually(t, func() bool { return db.worker.repair.request.Load() != nil }, time.Minute, time.Millisecond)
			n.blocks(1) // the successor header authenticates the recovery copy
			require.Eventually(t, func() bool {
				return n.app.CommitMultiStore().(*historyStore).Newest() < last
			}, time.Minute, time.Millisecond)
			n.blocks(1) // blocks continue meanwhile
			id = n.app.LastCommitID()
			require.NotZero(t, n.app.Query(proof).Code, "proofs end with the IAVL heights")
			require.Equal(t, wantLast, n.stateAt(last))
			require.DirExists(t, filepath.Join(n.dir, "application.db"), "a reader is open")
			var bank types.StoreKey
			for _, key := range n.app.GetStoreKeys() {
				if key.Name() == "bank" {
					bank = key
					break
				}
			}
			require.NotNil(t, bank)
			it := held.GetKVStore(bank).Iterator(nil, nil)
			require.True(t, it.Valid(), "the held view still reads")
			require.NoError(t, it.Close())
			it = nil
			if damage {
				// Lose a record after the copy passed, but before the last reader drains.
				keys, err := db.raw.NewIter(&pebble.IterOptions{LowerBound: []byte{flat.NSLive}, UpperBound: []byte{flat.NSLive + 1}})
				require.NoError(t, err)
				require.True(t, keys.First())
				require.NoError(t, db.raw.Delete(keys.Key(), pebble.Sync))
				require.NoError(t, keys.Close())
			}
			runtime.KeepAlive(held)
			held = nil
			if damage {
				require.Eventually(t, func() bool {
					runtime.GC()
					return db.worker.blocked.Load()
				}, time.Minute, 100*time.Millisecond)
				require.True(t, CanRepair(<-ComparisonFailure(db)))
				require.DirExists(t, filepath.Join(n.dir, "application.db"))
				require.ErrorIs(t, GuardSigner(db, logger)(new(countedSigner)).SignVote("chain", nil), errComparisonFailed)
				stop()
				return
			}
			require.Eventually(t, func() bool {
				runtime.GC()
				select {
				case <-db.worker.done:
					return true
				default:
					return false
				}
			}, time.Minute, 100*time.Millisecond, "worker did not finish")
			require.NoDirExists(t, filepath.Join(n.dir, "application.db"))
			require.NoDirExists(t, filepath.Join(n.dir, releasedName))
			copyID, err := checkRepairState(t.Context(), filepath.Join(n.dir, rescueName+".db"))
			require.NoError(t, err)
			require.Equal(t, base, copyID)
			if rejoin {
				files, err := filepath.Glob(filepath.Join(n.dir, "flat-recovery-rejected-*", "flat.db", "CURRENT"))
				require.NoError(t, err)
				require.Len(t, files, 1)
				saved, err := os.ReadFile(files[0])
				require.NoError(t, err)
				require.Empty(t, saved)
			}
			require.Equal(t, want, n.stateAt(1))
			require.Equal(t, id, n.app.LastCommitID())
			require.Equal(t, wantU, n.stateAt(last+1))
			stop()

			if !public {
				s := newChooser(n.dir, logger)
				require.NoError(t, os.Rename(s.path(flatName), filepath.Join(n.dir, "lost")))
				selected, err := s.chooseStore(t.Context(), 0, nil, &upgrades.Upgrade{}, func(first int64, before, hash []byte, parent func() (tmproto.Header, error)) error {
					require.Nil(t, parent)
					require.Nil(t, before)
					require.Equal(t, base.Version+1, first)
					require.Equal(t, base.Hash, hash)
					return nil
				})
				require.NoError(t, err)
				require.True(t, selected)
				n = &beforeReplay
			}

			// The next start has no IAVL store, and keeps a directory that only
			// has the name of a released one.
			unrelated := filepath.Join(n.dir, releasedName, "keep")
			require.NoError(t, os.Mkdir(filepath.Dir(unrelated), 0o700))
			require.NoError(t, os.WriteFile(unrelated, nil, 0o600))
			raw, err := OpenStore(n.dir, false, logger)
			require.NoError(t, err)
			both, err := WithRetainedHistory(raw, n.dir)
			require.NoError(t, err)
			require.FileExists(t, unrelated)
			option, err := StoreOption(both, logger)
			require.NoError(t, err)
			n.app = app.NewNibiruApp(logger, both, nil, true, sims.EmptyAppOptions{}, option)
			if !public {
				require.Equal(t, base, n.app.LastCommitID())
				n.blocks(int(id.Version - base.Version))
				require.Equal(t, id, n.app.LastCommitID())
			}
			require.Equal(t, want, n.stateAt(1))
			require.Equal(t, wantLast, n.stateAt(last))
			require.Equal(t, wantU, n.stateAt(last+1))
			closeStore, err := CloseStore(n.app)
			require.NoError(t, err)
			require.NoError(t, closeStore())
			require.NoError(t, both.Close())
		})
	}
}

// Reopening for deletes waits for iterators but not for their owner's reads,
// and from then on the database is refused as a recovery source.
func TestOldDBReopens(t *testing.T) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			dir := t.TempDir()
			db, err := dbm.NewDB("application", backend, dir)
			require.NoError(t, err)
			require.NoError(t, db.SetSync([]byte("k"), []byte("v")))
			require.NoError(t, db.Close())
			frozen, err := OpenFrozen(dir)
			require.NoError(t, err)
			old := &oldDB{dataDir: dir, db: frozen}
			it, err := old.Iterator(nil, nil)
			require.NoError(t, err)
			reopened := make(chan error, 1)
			go func() { reopened <- old.allowDeletes(t.Context()) }()
			for range 20 {
				time.Sleep(time.Millisecond)
				value, err := old.Get([]byte("k"))
				require.NoError(t, err)
				require.Equal(t, []byte("v"), value)
			}
			require.Empty(t, reopened)
			require.NoError(t, it.Close())
			require.NoError(t, <-reopened)
			_, err = openSource(old, log.NewNopLogger())
			require.ErrorContains(t, err, "has released heights")
			require.NoError(t, old.Delete([]byte("k")))
			require.NoError(t, old.remove(t.Context(), openRaw(t, dir)))
			require.NoDirExists(t, filepath.Join(dir, "application.db"))
			_, err = old.Get([]byte("k"))
			require.ErrorIs(t, err, errOldClosed)
			require.NoError(t, old.Close())
		})
	}
}

func TestRetryHistory(t *testing.T) {
	for _, stop := range []bool{true, false} {
		ctx, cancel := context.WithCancel(t.Context())
		calls := 0
		retryHistory(ctx, log.NewNopLogger(), func(context.Context) error {
			calls++
			if stop {
				cancel()
			}
			if calls == 3 {
				return nil
			}
			return fmt.Errorf("temporary read failure")
		}, time.Millisecond)
		cancel()
		if stop {
			require.Equal(t, 1, calls)
		} else {
			require.Equal(t, 3, calls)
		}
	}
}
