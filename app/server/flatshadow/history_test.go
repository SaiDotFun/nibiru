//go:build pebbledb

package flatshadow

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestHistoryRestart(t *testing.T) { testHistoryRestart(t, false) }
func TestHistoryRejoin(t *testing.T)  { testHistoryRestart(t, true) }

func testHistoryRestart(t *testing.T, rejoin bool) {
	for _, backend := range []dbm.BackendType{dbm.PebbleDBBackend, dbm.GoLevelDBBackend} {
		t.Run(string(backend), func(t *testing.T) {
			engine = backend
			t.Cleanup(func() { engine = dbm.PebbleDBBackend })
			n := newNode(t)
			const last = 135
			n.blocks(last)
			want := n.stateAt(1)
			require.NoError(t, n.db.Close())
			flat, err := choose(n.dir, last+1)
			require.NoError(t, err)
			require.True(t, flat)
			logger := log.NewNopLogger()
			if rejoin {
				old := *n
				old.openDB()
				old.app = app.NewNibiruApp(logger, old.db, nil, true, sims.EmptyAppOptions{})
				old.blocks(1)
				require.NoError(t, old.db.Close())
			}
			open := func(mode string) (withFrozen, func()) {
				previous := trialHistoryMode
				trialHistoryMode = func() string { return mode }
				defer func() { trialHistoryMode = previous }()
				db, err := OpenStore(n.dir, false, logger)
				require.NoError(t, err)
				both, err := WithRetainedHistory(db, n.dir)
				require.NoError(t, err)
				option, err := StoreOption(both, logger)
				require.NoError(t, err)
				n.app = app.NewNibiruApp(logger, both, nil, true, sims.EmptyAppOptions{}, option)
				closeStore, err := CloseStore(n.app)
				require.NoError(t, err)
				return both.(withFrozen), func() {
					require.NoError(t, closeStore())
					require.NoError(t, both.Close())
				}
			}
			db, stop := open("interrupt")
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
			require.NotNil(t, db.worker.done)
			select {
			case <-db.worker.done:
			case <-time.After(time.Minute):
				t.Fatal("worker did not finish")
			}
			oldest, found, err := backfill.Oldest(db.raw)
			require.NoError(t, err)
			require.True(t, found)
			require.EqualValues(t, 1, oldest)
			require.Equal(t, want, n.stateAt(1))
			require.Equal(t, id, n.app.LastCommitID())
			require.Equal(t, wantU, n.stateAt(last+1))
			stop()
			if rejoin {
				original, err := OpenFrozen(n.dir)
				require.NoError(t, err)
				require.EqualValues(t, last+1, rootmulti.GetLatestVersion(original))
				require.NoError(t, original.Close())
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
