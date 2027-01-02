//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestScheduledReplay(t *testing.T) {
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	originalStep := atStep
	defer func() { atStep = originalStep }()
	n := newNode(t)
	app.Upgrades = successor
	n.blocks(2)
	store := n.app.CommitMultiStore().GetKVStore(n.app.GetKey("wasm"))
	rng := rand.New(rand.NewSource(1))
	for i := range 10000 {
		value := make([]byte, 80)
		rng.Read(value)
		store.Set(binary.BigEndian.AppendUint32([]byte{0xff}, uint32(i)), value)
	}
	plan := upgradetypes.Plan{Name: scheduledName, Height: switchAt, Info: "trial"}
	n.schedule(plan)
	n.blocks(2)
	prep := time.Now()
	// Without a copy beside the node, only an interrupted import leaves one.
	modes, importedAt := []string{"iavl", "direct", "resumed"}, int64(switchAt-1)
	if copyBeside != nil {
		modes, importedAt = []string{"iavl", "direct", "staged", "resumed", "missing-journal"}, 5
		copyBeside(n, switchAt-5)
	} else {
		n.blocks(switchAt - 5)
	}
	t.Logf("preparation through height %d including three blocks=%s", n.height, time.Since(prep))
	last := n.app.LastCommitID()
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(n.dir, upgradetypes.UpgradeInfoFilename), raw, 0600))
	require.NoError(t, n.db.Close())
	var states [2][]string
	var results [2]*abci.ResponseFinalizeBlock
	var roots [2][]byte
	var flatRoots [2][]byte
	for _, mode := range modes {
		r := n.in(t.TempDir())
		if mode == "iavl" || mode == "direct" {
			require.NoError(t, os.CopyFS(filepath.Join(r.dir, "application.db"), os.DirFS(filepath.Join(n.dir, "application.db"))))
			require.NoError(t, os.WriteFile(filepath.Join(r.dir, upgradetypes.UpgradeInfoFilename), raw, 0600))
		} else {
			require.NoError(t, os.CopyFS(r.dir, os.DirFS(n.dir)))
		}
		if mode == "missing-journal" {
			// Keep the journal as evidence, out of the successor's search path.
			require.NoError(t, os.Rename(filepath.Join(r.dir, journalDir), filepath.Join(r.dir, "held-journal")))
		}
		if mode == "resumed" {
			if copyBeside == nil {
				r.interruptReplay("holding")
			} else {
				r.interruptReplay("comparing")
			}
		}
		var imported, compared bool
		atStep = func(step string) {
			if step == "comparing" {
				compared = true
			} else if step == "imported" {
				imported = true
			}
		}
		start := time.Now()
		closeStore := r.openReplay(mode != "iavl")
		atStep = originalStep
		require.Equal(t, mode == "direct" || mode == "missing-journal", imported)
		deferred := imported || (mode == "resumed" && copyBeside == nil)
		require.Equal(t, mode != "iavl" && !deferred, compared)
		if deferred {
			pending, err := prune.PendingComparison(r.db.(pebbleBacked).DB())
			require.NoError(t, err)
			require.EqualValues(t, switchAt-1, pending)
		}
		require.Equal(t, last, r.app.LastCommitID())
		var scan time.Duration
		for i := range 2 {
			h := int64(switchAt + i)
			stamp := n.time.Add(time.Duration(i+1) * time.Hour)
			hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h))
			req := &abci.RequestFinalizeBlock{
				Height: h, Time: stamp, Hash: hash,
				Header: &tmproto.Header{
					Height: h, Time: stamp, AppHash: r.app.LastCommitID().Hash,
					LastBlockId: tmproto.BlockID{Hash: r.parent},
				},
			}
			server := r.app.ABCIServer()
			res, err := server.FinalizeBlock(t.Context(), req)
			require.NoError(t, err)
			_, err = server.Commit(t.Context(), &abci.RequestCommit{})
			require.NoError(t, err)
			end := time.Now()
			r.parent = hash
			require.Equal(t, h, r.app.LastCommitID().Version)
			require.Equal(t, res.AppHash, r.app.LastCommitID().Hash)
			t.Logf("%s height=%d elapsed=%s root=%X", mode, h, end.Sub(start)-scan, res.AppHash)
			root := res.AppHash
			res.AppHash = nil
			state := r.state()
			if i == 1 {
				// Staking records the previous commitment in the new header.
				key := stakingtypes.GetHistoricalInfoKey(h)
				raw := r.app.CommitMultiStore().GetKVStore(r.app.UnsafeFindStoreKey(stakingtypes.StoreKey)).Get(key)
				var info stakingtypes.HistoricalInfo
				require.NoError(t, info.Unmarshal(raw))
				encoded, err := info.Marshal()
				require.NoError(t, err)
				require.Equal(t, raw, encoded)
				require.Equal(t, []byte(req.Header.AppHash), []byte(info.Header.AppHash))
				idx := slices.Index(state, fmt.Sprintf("staking/%X=%X", key, raw))
				require.GreaterOrEqual(t, idx, 0)
				info.Header.AppHash = nil
				normalized, err := info.Marshal()
				require.NoError(t, err)
				state[idx] = fmt.Sprintf("staking/%X=%X", key, normalized)
			}
			if mode == "iavl" {
				states[i], results[i], roots[i] = state, res, root
			} else {
				require.Equal(t, results[i], res)
				require.Equal(t, states[i], state)
				require.NotEqual(t, roots[i], root)
				if mode == "direct" {
					flatRoots[i] = root
				} else {
					require.Equal(t, flatRoots[i], root)
				}
			}
			scan += time.Since(end)
		}
		if mode != "iavl" {
			// The comparison reads both branches and leaves for 10,000
			// extra keys at 1,000 reads/s, after the first commit.
			require.Eventually(t, func() bool {
				passed, err := prune.ComparisonPassed(r.db.(pebbleBacked).DB(), switchAt-1, last.Hash)
				return passed && err == nil
			}, time.Minute, 10*time.Millisecond)
		}
		final := r.app.LastCommitID()
		closeStore()
		if mode == "direct" || mode == "missing-journal" {
			require.EqualValues(t, switchAt-1, r.importedAt())
		} else if mode != "iavl" {
			require.Equal(t, importedAt, r.importedAt())
		}
		if mode != "iavl" {
			closeAgain := r.openReplay(true)
			require.Equal(t, final, r.app.LastCommitID())
			closeAgain()
		}
	}
}

func (n *node) chooseReplay(ctx context.Context) (bool, error) {
	return ChooseScheduled(ctx, n.dir, false, nil, func() (dbm.DB, error) { return dbm.NewDB("application", engine, n.dir) }, log.NewNopLogger())
}

// interruptReplay stops the scheduled switch in an orderly way at step.
func (n *node) interruptReplay(step string) {
	ctx, cancel := context.WithCancel(n.t.Context())
	defer cancel()
	original := atStep
	defer func() { atStep = original }()
	atStep = func(now string) {
		if now == step {
			cancel()
		}
	}
	flat, err := n.chooseReplay(ctx)
	require.ErrorIs(n.t, err, context.Canceled)
	require.False(n.t, flat)
}

// ordinarySuccessor models the IAVL control binary built with only the
// ordinary e2e upgrade tag. A real flat successor never runs this handler on IAVL.
func ordinarySuccessor(db dbm.DB) *app.NibiruApp {
	saved := app.Upgrades
	defer func() { app.Upgrades = saved }()
	app.Upgrades = slices.Clone(saved)
	for i := range app.Upgrades {
		if app.Upgrades[i].UpgradeName == scheduledName {
			app.Upgrades[i].FlatStore = nil
		}
	}
	return app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{})
}

func (n *node) openReplay(useFlat bool) func() {
	t := n.t
	logger := log.NewNopLogger()
	if !useFlat {
		n.openDB()
		n.app = ordinarySuccessor(n.db)
		return func() { require.NoError(t, n.db.Close()) }
	}
	flat, err := n.chooseReplay(t.Context())
	require.NoError(t, err)
	require.True(t, flat)
	db, err := OpenStore(n.dir, false, logger)
	require.NoError(t, err)
	db, err = WithRetainedHistory(db, n.dir)
	require.NoError(t, err)
	n.db = db
	option, err := StoreOption(db, logger)
	require.NoError(t, err)
	n.app = app.NewNibiruApp(logger, db, nil, true, sims.AppOptionsMap{"chain-id": "nibiru-localnet-0"}, option)
	closeStore, err := CloseStore(n.app)
	require.NoError(t, err)
	return func() { require.NoError(t, closeStore()); require.NoError(t, db.Close()) }
}
