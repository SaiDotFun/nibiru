//go:build pebbledb

package flatshadow

import (
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlprune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestHistoryRestart(t *testing.T) { testHistoryRestart(t, false, true, false) }
func TestHistoryRejoin(t *testing.T)  { testHistoryRestart(t, true, true, false) }

func TestHistoryDefaultCleanup(t *testing.T) { testHistoryRestart(t, false, false, false) }

func TestHistoryLiveDamage(t *testing.T) { testHistoryRestart(t, false, true, true) }

func testHistoryRestart(t *testing.T, rejoin, public, damage bool) {
	const last = 135
	previous, compared, poll, heights := engine, comparisonPassed, releasePoll, releaseHeights
	t.Cleanup(func() {
		engine, comparisonPassed, releasePoll, releaseHeights = previous, compared, poll, heights
	})
	releasePoll, releaseHeights = 10*time.Millisecond, 50

	type comparison struct {
		hash   []byte
		passed atomic.Bool
	}
	var checks sync.Map // one comparison per chain, across database reopens
	comparisonPassed = func(r pebble.Reader, height int64, hash []byte) (bool, error) {
		value, _ := checks.Load(r)
		check, ok := value.(*comparison)
		if !ok || height != last || !bytes.Equal(hash, check.hash) {
			return false, fmt.Errorf("asked about height %d, hash %X", height, hash)
		}
		return check.passed.Load(), nil
	}

	// Opens set trialHistoryMode and register a process-wide codec. Keep
	// those serial while the two rate-limited history workers run together.
	var openMu sync.Mutex
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			engine = backend
			n := newNode(t)
			n.blocks(last)
			want := n.stateAt(1)
			wantLast, lastHash := n.stateAt(last), n.app.LastCommitID().Hash
			check := &comparison{hash: lastHash}
			home := t.TempDir()
			require.NoError(t, os.CopyFS(filepath.Join(home, "data", "wasm"), os.DirFS("data/wasm")))
			opts := sims.AppOptionsMap{flags.FlagHome: home}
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
				openMu.Lock()
				defer openMu.Unlock()
				previous := trialHistoryMode
				trialHistoryMode = func() string { return mode }
				defer func() { trialHistoryMode = previous }()
				db, err := OpenStore(n.dir, false, logger)
				require.NoError(t, err)
				both, err := WithHistoryRate(db, n.dir, budget)
				require.NoError(t, err)
				frozen := both.(withFrozen)
				checks.Store(frozen.raw, check)
				option, err := StoreOption(both, logger)
				require.NoError(t, err)
				n.app = app.NewNibiruApp(logger, both, nil, true, opts, append([]func(*baseapp.BaseApp){option}, more...)...)
				if !public {
					n.app.CommitMultiStore().SetPruning(pruningtypes.NewPruningOptions(pruningtypes.PruningNothing))
				}
				closeStore, err := CloseStore(n.app)
				require.NoError(t, err)
				return frozen, func() {
					require.NoError(t, closeStore())
					require.NoError(t, both.Close())
					checks.Delete(frozen.raw)
				}
			}
			// Only setup uses the package-wide engine. Reopens detect it on disk.
			t.Parallel()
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
			require.Eventually(t, func() bool {
				info, err := db.worker.source.Get([]byte(fmt.Sprintf("s/%d", last-1)))
				return err == nil && info == nil
			}, time.Minute, time.Millisecond, "indexed heights wait for comparison")
			n.blocks(2)
			require.Equal(t, done, db.worker.done)
			require.Equal(t, want, n.stateAt(1))
			id := n.app.LastCommitID()
			boundary := n.app.CommitMultiStore().(*historyStore).Newest()
			require.Less(t, boundary, int64(last))
			stop()
			select {
			case <-done:
			default:
				t.Fatal("worker survived close")
			}

			db, stop = open("default")
			require.Equal(t, id, n.app.LastCommitID())
			require.LessOrEqual(t, n.app.CommitMultiStore().(*historyStore).Newest(), boundary)
			require.NotNil(t, db.worker.done)
			indexed := func() bool {
				oldest, found, err := backfill.Oldest(db.raw)
				return err == nil && found && oldest == 1
			}
			require.Eventually(t, indexed, time.Minute, 10*time.Millisecond)
			// The index is complete, but the comparison has not passed.
			time.Sleep(10 * releasePoll)
			source, err := openSource(db.frozen, logger)
			require.NoError(t, err)
			require.Equal(t, lastHash, source.last.Hash)
			proof := abci.RequestQuery{Path: "/store/bank/key", Data: []byte{2}, Height: last, Prove: true}
			require.NotZero(t, n.app.Query(proof).Code, "retired proofs are unavailable")
			require.Equal(t, wantLast, n.stateAt(last))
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

			// No public snapshot will be due before cleanup finishes.
			if public {
				snapshotStore, err := snapshots.NewStore(dbm.NewMemDB(), t.TempDir())
				require.NoError(t, err)
				db, stop = open("default", baseapp.SetSnapshot(snapshotStore, snapshottypes.NewSnapshotOptions(1000, 2)))
			} else {
				db, stop = open("default")
			}
			store := n.app.CommitMultiStore().(*historyStore)
			require.EqualValues(t, last, store.ReplayBaseHeight())
			held, err := store.FrozenView(1)
			require.NoError(t, err)
			n.blocks(1)
			require.DirExists(t, filepath.Join(n.dir, "application.db"), "the repair tree stays until comparison passes")
			check.passed.Store(true)
			n.blocks(1)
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
				// Lose a record after comparison passed, but before the last reader drains.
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
			require.Zero(t, store.ReplayBaseHeight())
			require.Equal(t, want, n.stateAt(1))
			require.Equal(t, id, n.app.LastCommitID())
			require.Equal(t, wantU, n.stateAt(last+1))
			stop()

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
			openMu.Lock()
			n.app = app.NewNibiruApp(logger, both, nil, true, opts, option)
			openMu.Unlock()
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
			old.replayBase.Store(10)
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
			require.Zero(t, old.replayBase.Load())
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

// Track the first older commit read by the index, including after a restart.
type spanProbe struct {
	dbm.DB
	started   atomic.Bool
	comparing atomic.Bool
	resume    <-chan struct{}
}

func (p *spanProbe) Get(key []byte) ([]byte, error) {
	if string(key) == "s/87" {
		p.started.Store(true)
	}
	// The comparison reads root records. The index gets its roots from
	// commit info. Hold the comparison across the switch to writable.
	if p.resume != nil && bytes.HasSuffix(key, binary.BigEndian.AppendUint64([]byte("/r"), 88)) {
		p.comparing.Store(true)
		<-p.resume
	}
	return p.DB.Get(key)
}

func TestHistoryExpireDuringSpan(t *testing.T) {
	for _, tc := range []struct {
		backend dbm.BackendType
		restart bool
	}{{dbm.PebbleDBBackend, false}, {dbm.GoLevelDBBackend, true}} {
		t.Run(string(tc.backend), func(t *testing.T) {
			previous := engine
			engine = tc.backend
			t.Cleanup(func() { engine = previous })
			n := newNode(t)
			n.blocks(88)
			require.NoError(t, n.db.Close())
			n.switchDirect()
			logger := log.NewNopLogger()
			audit, resume := context.WithCancel(t.Context())
			open := func() (withFrozen, *spanProbe, func()) {
				db, err := OpenStore(n.dir, false, logger)
				require.NoError(t, err)
				both, err := WithHistoryRate(db, n.dir, 500)
				require.NoError(t, err)
				old := both.(withFrozen)
				probe := &spanProbe{DB: old.frozen}
				if !tc.restart {
					require.NoError(t, prune.HoldComparison(old.raw, 88))
					probe.resume = audit.Done()
				}
				old.frozen = probe
				option, err := StoreOption(old, logger)
				require.NoError(t, err)
				n.app = app.NewNibiruApp(logger, old, nil, true, sims.EmptyAppOptions{}, option)
				n.app.CommitMultiStore().SetPruning(pruningtypes.NewCustomPruningOptions(85, 10))
				closeStore, err := CloseStore(n.app)
				require.NoError(t, err)
				return old, probe, func() {
					require.NoError(t, closeStore())
					require.NoError(t, old.Close())
				}
			}
			old, probe, stop := open()
			n.blocks(1) // U=89, before the first pruning step.
			if tc.restart {
				stop()
				old, probe, stop = open()
			}
			defer stop()
			defer resume()
			if !tc.restart {
				require.Eventually(t, probe.comparing.Load, 10*time.Second, 10*time.Millisecond)
			}
			require.Eventually(t, probe.started.Load, 10*time.Second, 10*time.Millisecond)
			check := func(want int64) {
				t.Helper()
				require.Eventually(t, func() bool {
					root, err := iavlprune.OldestRoot(old.worker.source)
					return err == nil && root == want
				}, 15*time.Second, 50*time.Millisecond, "oldest IAVL root should be %d", want)
				oldest, found, err := backfill.Oldest(old.raw)
				require.NoError(t, err)
				require.True(t, found)
				require.EqualValues(t, 88, oldest, "release waited for publication")
			}
			check(1)
			n.blocks(1)
			check(5)
			resume()
			n.blocks(10)
			check(15)
			if !tc.restart {
				require.Eventually(t, func() bool {
					pending, err := prune.PendingComparison(old.raw)
					return err == nil && pending == 0
				}, 15*time.Second, 50*time.Millisecond)
			}
		})
	}
}

func TestDisabledIndexKeepsComparisonSigner(t *testing.T) {
	previous := trialHistoryMode
	trialHistoryMode = func() string { return "disabled" }
	t.Cleanup(func() { trialHistoryMode = previous })
	s, _ := pendingStore(t)
	require.Equal(t, "disabled", s.db.worker.mode)
	require.NotNil(t, GuardSigner(s.db, s.logger))
}
