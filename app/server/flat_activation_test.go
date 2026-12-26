//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package server

import (
	"bytes"
	"encoding/binary"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	bftconsensus "github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

func activationSource(t *testing.T, tip int64) (*sdkserver.Context, map[int64][]byte) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	dir := filepath.Join(ctx.Config.RootDir, "data")
	db, err := dbm.NewDB("application", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	node, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	hashes := map[int64][]byte{}
	server := node.ABCIServer()
	for h := int64(1); h <= min(3, tip); h++ {
		now := time.Unix(1700000000+h, 0).UTC()
		header := tmproto.Header{Height: h, Time: now, AppHash: node.LastCommitID().Hash}
		if h == 3 {
			cache := node.CommitMultiStore().CacheMultiStore()
			require.NoError(t, node.UpgradeKeeper.ScheduleUpgrade(sdk.NewContext(cache, header, false, ctx.Logger), upgradetypes.Plan{Name: "e2e-x-upgrade-next", Height: 4}))
			cache.Write()
		}
		_, err = server.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: h, Time: now, Header: &header, Hash: make([]byte, 32)})
		require.NoError(t, err)
		_, err = server.Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
		hashes[h] = node.LastCommitID().Hash
	}
	if tip == 4 {
		// Simulate the predecessor committing U without the flat handler.
		hashes[4] = node.CommitMultiStore().Commit().Hash
	}
	require.NoError(t, db.Close())
	return ctx, hashes
}

func TestActivationReplayCallback(t *testing.T) {
	ctx, hashes := activationSource(t, 4)
	dir := ctx.Config.DBDir()
	open := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, dir) }
	const chain = "nibiru-localnet-0"
	choose := func() (bool, error) {
		return flatshadow.ChooseActivation(t.Context(), dir, chain, false, nil, open, ctx.Logger, func(first int64, before, stale []byte, parent func() (tmproto.Header, error)) error {
			require.EqualValues(t, 4, first)
			require.Equal(t, hashes[3], before)
			require.Equal(t, hashes[4], stale)
			return checkFlatReplay(ctx.Config, chain, first, before, stale, parent)
		})
	}
	writeConsensus(t, ctx, hashes, 4, 0)
	height, hash, err := consensusTip(ctx.Config, chain, 2, nil)
	require.NoError(t, err)
	require.EqualValues(t, 4, height)
	require.Equal(t, hashes[4], hash)
	_, _, err = consensusTip(ctx.Config, "another-chain", 2, nil)
	require.ErrorContains(t, err, "unexpected consensus chain")
	for _, h := range []int64{2, 4} {
		candidate, _, err := consensusTip(ctx.Config, chain, h, hashes[h])
		require.NoError(t, err)
		require.Zero(t, candidate, "a verified flat commit must not depend on IAVL")
	}
	candidate, _, err := consensusTip(ctx.Config, chain, 4, []byte("another commit"))
	require.NoError(t, err)
	require.EqualValues(t, 4, candidate)
	blocksPath := filepath.Join(dir, "blockstore.db")
	require.NoError(t, os.Rename(blocksPath, blocksPath+".saved"))
	_, _, err = consensusTip(ctx.Config, chain, 2, nil)
	require.ErrorContains(t, err, "missing blocks")
	flat, err := choose()
	require.ErrorContains(t, err, "missing blockstore")
	require.False(t, flat)
	require.NoError(t, os.Rename(blocksPath+".saved", blocksPath))
	flat, err = choose()
	require.NoError(t, err)
	require.True(t, flat)
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		require.EqualValues(t, 4, blocks.Height())
		require.EqualValues(t, 3, state.LastBlockHeight)
		require.Equal(t, hashes[3], state.AppHash)
	})
	height, hash, err = consensusTip(ctx.Config, chain, 2, nil)
	require.NoError(t, err)
	require.EqualValues(t, 3, height)
	require.Equal(t, hashes[3], hash)

	// A finished import can outlive an interrupted consensus state save.
	for _, tip := range []int64{2, 1} {
		restart := sdkserver.NewDefaultContext()
		restart.Config.SetRoot(t.TempDir())
		restart.Config.DBBackend = string(dbm.PebbleDBBackend)
		restart.Viper.Set(flags.FlagHome, restart.Config.RootDir)
		restart.Viper.Set(flags.FlagChainID, chain)
		for _, name := range []string{"application.db", "flat.db"} {
			require.NoError(t, os.CopyFS(filepath.Join(restart.Config.DBDir(), name), os.DirFS(filepath.Join(dir, name))))
		}
		writeConsensus(t, restart, hashes, tip, 3-tip)
		consensus(t, restart.Config, func(_ *store.BlockStore, states sm.Store) {
			require.NoError(t, states.SaveFinalizeBlockResponse(3, &abci.ResponseFinalizeBlock{AppHash: hashes[3]}))
		})
		require.NoError(t, chooseStore(restart, true))
		require.True(t, restart.Viper.GetBool(flatshadow.StoreFlag))
	}
}

// A node that joined from a snapshot at U-1 never stored that block. If its
// predecessor ran U on IAVL, startup must still make block U pending again.
func TestActivationWithoutParentBlock(t *testing.T) {
	for _, tc := range []struct {
		name                                string
		parent, backup                      bool // block U-1 is stored; application.db ends at U-1
		noHistory, differentHeader          bool
		comparison, interrupted             bool
		otherRoot, sameHeight, matchingIAVL bool
		skipped                             bool
		err                                 string
	}{
		{name: "parent stored", parent: true},
		{name: "joined at U-1"},
		{name: "joined, application backup", backup: true},
		{name: "joined, comparison at U", backup: true, comparison: true},
		{name: "rebuild from predecessor", backup: true, interrupted: true},
		{name: "equal height after skipped plan", backup: true, interrupted: true, matchingIAVL: true, skipped: true},
		{name: "equal height matching IAVL", backup: true, interrupted: true, matchingIAVL: true},
		{name: "equal height with predecessor", backup: true, interrupted: true, sameHeight: true},
		{name: "check source at first switch", backup: true, otherRoot: true, err: "does not bind the retained IAVL root"},
		{name: "check source before rebuild", backup: true, interrupted: true, otherRoot: true, err: "does not bind the retained IAVL root"},
		{name: "joined, no staking history", noHistory: true, err: "no staking history at 3"},
		{name: "joined, different header", differentHeader: true, err: "does not match the parent of upgrade block 4"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const chain = "nibiru-localnet-0"
			ctx := sdkserver.NewDefaultContext()
			ctx.Config.SetRoot(t.TempDir())
			ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
			ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
			ctx.Viper.Set(flags.FlagChainID, chain)
			ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
			db, err := dbm.NewDB("application", dbm.PebbleDBBackend, filepath.Join(ctx.Config.RootDir, "data"))
			require.NoError(t, err)
			node, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
			baseapp.SetChainID(chain)(node.BaseApp)
			server := node.ABCIServer()

			signer := cmttypes.NewMockPV()
			pub, err := signer.GetPubKey()
			require.NoError(t, err)
			start := time.Unix(1700000000, 0).UTC()
			genesis := &cmttypes.GenesisDoc{
				ChainID: chain, GenesisTime: start,
				Validators: []cmttypes.GenesisValidator{{Address: pub.Address(), PubKey: pub, Power: 1}},
			}
			require.NoError(t, genesis.ValidateAndComplete())
			state, err := sm.MakeGenesisState(genesis)
			require.NoError(t, err)
			type decided struct {
				state  sm.State // after the block
				block  *cmttypes.Block
				parts  *cmttypes.PartSet
				commit *cmttypes.Commit
			}
			var chainData [5]decided
			commit := &cmttypes.Commit{}
			for h := int64(1); h <= 4; h++ {
				block, err := state.MakeBlock(h, nil, commit, nil, pub.Address())
				require.NoError(t, err)
				parts, err := block.MakePartSet(cmttypes.BlockPartSizeBytes)
				require.NoError(t, err)
				id := cmttypes.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
				vote := &cmttypes.Vote{
					Type: tmproto.PrecommitType, Height: h, BlockID: id,
					Timestamp: start.Add(time.Duration(h) * time.Second), ValidatorAddress: pub.Address(),
				}
				signed := vote.ToProto()
				require.NoError(t, signer.SignVote(chain, signed))
				commit = &cmttypes.Commit{Height: h, BlockID: id, Signatures: []cmttypes.CommitSig{{
					BlockIDFlag: cmttypes.BlockIDFlagCommit, ValidatorAddress: pub.Address(),
					Timestamp: vote.Timestamp, Signature: signed.Signature,
				}}}
				hash := []byte("the IAVL result at U, not in a backup")
				if h < 4 {
					header := block.Header.ToProto()
					if h == 3 && !tc.skipped {
						cache := node.CommitMultiStore().CacheMultiStore()
						sdkCtx := sdk.NewContext(cache, *header, false, ctx.Logger)
						require.NoError(t, node.UpgradeKeeper.ScheduleUpgrade(sdkCtx, upgradetypes.Plan{Name: "e2e-x-upgrade-next", Height: 4}))
						if tc.noHistory {
							params := node.StakingKeeper.GetParams(sdkCtx)
							params.HistoricalEntries = 0
							require.NoError(t, node.StakingKeeper.SetParams(sdkCtx, params))
						}
						cache.Write()
						if tc.differentHeader {
							header.Time = header.Time.Add(time.Nanosecond)
						}
					}
					_, err = server.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: h, Time: header.Time, Header: header, Hash: block.Hash()})
					require.NoError(t, err)
					_, err = server.Commit(t.Context(), &abci.RequestCommit{})
					require.NoError(t, err)
					hash = node.LastCommitID().Hash
					if h == 3 && tc.otherRoot {
						hash = bytes.Repeat([]byte{1}, 32)
					}
				} else if !tc.backup {
					// Simulate the predecessor committing U without the flat handler.
					hash = node.CommitMultiStore().Commit().Hash
				}
				state = state.Copy()
				state.LastBlockHeight, state.LastBlockID, state.LastBlockTime = h, id, block.Time
				state.LastValidators, state.Validators = state.Validators, state.NextValidators
				state.NextValidators = state.NextValidators.CopyIncrementProposerPriority(1)
				state.AppHash, state.LastResultsHash = hash, sm.TxResultsHash(nil)
				if h == 3 { // what state sync records for a snapshot at 3
					state.LastHeightValidatorsChanged, state.LastHeightConsensusParamsChanged = 5, 4
				}
				chainData[h] = decided{state, block, parts, commit}
			}
			require.NoError(t, db.Close())
			before, after := chainData[3], chainData[4]
			consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
				require.NoError(t, states.Bootstrap(before.state))
				if tc.parent {
					blocks.SaveBlock(before.block, before.parts, before.commit)
				} else {
					require.NoError(t, blocks.SaveSeenCommit(3, before.commit))
				}
				blocks.SaveBlock(after.block, after.parts, after.commit)
				require.NoError(t, states.SaveFinalizeBlockResponse(4, &abci.ResponseFinalizeBlock{AppHash: after.state.AppHash}))
				if (!tc.interrupted || tc.sameHeight) && !tc.otherRoot {
					require.NoError(t, states.Save(after.state))
				}
			})

			var old os.FileInfo
			if tc.interrupted {
				dir := ctx.Config.DBDir()
				activeHeight := int64(4)
				if tc.matchingIAVL {
					activeHeight = 3
				}
				other := flatNode(t, activeHeight, 3, 1)
				require.NoError(t, os.Rename(filepath.Join(other.Config.DBDir(), "flat.db"), filepath.Join(dir, "flat.db")))
				require.NoError(t, os.WriteFile(filepath.Join(dir, "flat-store.used"), nil, 0600))
				markSwitched(t, dir, uint64(activeHeight))
				old, err = os.Stat(filepath.Join(dir, "flat.db"))
				require.NoError(t, err)
			}
			if tc.skipped {
				// No pending plan in the matching IAVL state. A rebuild would
				// stop here instead of retiring the superseded flat store.
				for range 2 {
					require.NoError(t, chooseStore(ctx, true))
					require.False(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
				}
				saved, err := filepath.Glob(filepath.Join(ctx.Config.DBDir(), "flat-superseded-*", "flat.db"))
				require.NoError(t, err)
				require.Len(t, saved, 1)
				info, err := os.Stat(saved[0])
				require.NoError(t, err)
				require.True(t, os.SameFile(old, info))
				return
			}
			if tc.comparison {
				// First prepare the switch with U pending. Then simulate a
				// result at U that the background comparison rejected.
				require.NoError(t, chooseStore(ctx, true))
				consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
					wrong := after.state
					wrong.AppHash = []byte("rejected result")
					require.NoError(t, states.Save(wrong))
				})
				dir := filepath.Join(ctx.Config.RootDir, "data")
				require.NoError(t, os.WriteFile(filepath.Join(dir, "flat-store.used"), nil, 0600))
				require.NoError(t, os.Link(filepath.Join(dir, "flat-store.used"), filepath.Join(dir, "flat-copy.differs")))
			}
			for range 2 { // the second start finds block U pending, or refuses again
				err = chooseStore(ctx, true)
				if tc.err != "" {
					require.ErrorContains(t, err, tc.err)
					if tc.otherRoot {
						cur, statErr := os.Stat(filepath.Join(ctx.Config.DBDir(), "flat.db"))
						if old == nil {
							require.ErrorIs(t, statErr, os.ErrNotExist)
						} else {
							require.NoError(t, statErr)
							require.True(t, os.SameFile(old, cur))
						}
					}
				} else {
					require.NoError(t, err)
					require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
				}
			}
			consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
				got, err := states.Load()
				require.NoError(t, err)
				require.EqualValues(t, 4, blocks.Height())
				require.True(t, blocks.LoadBlockMeta(4).BlockID.Equals(after.state.LastBlockID))
				if tc.err != "" {
					expected := after.state
					if tc.otherRoot {
						expected = before.state
					}
					require.Equal(t, expected.Bytes(), got.Bytes(), "a refused repair changes nothing")
					return
				}
				require.Equal(t, before.state.Bytes(), got.Bytes())
				// The handshake validates block U against the restored state.
				conns := proxy.NewAppConns(proxy.NewLocalClientCreator(abci.NewBaseApplication()), proxy.NopMetrics())
				require.NoError(t, conns.Start())
				defer func() { require.NoError(t, conns.Stop()) }()
				_, err = bftconsensus.NewHandshaker(states, got, blocks, genesis).ReplayBlocks(got, got.AppHash, 3, conns)
				require.NoError(t, err)
				got, err = states.Load()
				require.NoError(t, err)
				require.EqualValues(t, 4, got.LastBlockHeight)
			})
		})
	}
}

func TestPrunedFlatSuccessor(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	const chain = "nibiru-localnet-0"
	hashes := map[int64][]byte{1: {1}, 2: {2}, 3: {3}, 4: {4}}
	writeConsensus(t, ctx, hashes, 4, 0)
	height, hash, err := consensusTip(ctx.Config, chain, 2, []byte("different"))
	require.NoError(t, err)
	require.EqualValues(t, 4, height)
	require.Equal(t, hashes[4], hash)
	for _, retainHeader := range []bool{true, false} {
		if !retainHeader {
			ctx.Config.SetRoot(t.TempDir())
			writeConsensus(t, ctx, hashes, 4, 0)
		}
		consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
			state, err := states.Load()
			require.NoError(t, err)
			if !retainHeader {
				state.ConsensusParams.Evidence.MaxAgeNumBlocks = 0
				state.ConsensusParams.Evidence.MaxAgeDuration = 0
				state.LastBlockTime = state.LastBlockTime.Add(time.Hour)
			}
			_, _, err = blocks.PruneBlocks(4, state)
			require.NoError(t, err)
			require.Equal(t, retainHeader, blocks.LoadBlockMeta(3) != nil)
		})
		require.ErrorContains(t, checkFlatReplay(ctx.Config, chain, 3, nil, nil, nil), "join the chain again")
		height, hash, err = consensusTip(ctx.Config, chain, 2, hashes[2])
		require.NoError(t, err)
		require.EqualValues(t, 4, height)
		require.Equal(t, hashes[4], hash)
	}
}

func TestInterruptedFlatCommit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		height  int64
		wantErr string
	}{
		{"matching", 3, ""},
		{"missing", 3, "load saved block result"},
		{"different", 3, "differs from saved block result"},
		{"empty", 3, "differs from saved block result"},
		{"too far", 2, "ahead of consensus"},
		{"same height", 4, "differs from consensus"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := flatNode(t, 4, tc.height, min(1, 4-tc.height))
			if tc.height == 4 {
				consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
					st, err := states.Load()
					require.NoError(t, err)
					st.AppHash = []byte("different")
					require.NoError(t, states.Save(st))
				})
			}
			ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
			ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
			db, err := pebble.Open(filepath.Join(ctx.Config.DBDir(), "flat.db"), &pebble.Options{})
			require.NoError(t, err)
			info, err := multi.NewStore(db, ctx.Logger).GetCommitInfo(4)
			require.NoError(t, err)
			u := binary.BigEndian.AppendUint64(nil, 3)
			require.NoError(t, db.Set(flat.MetaKey("switch/height"), u, pebble.Sync))
			require.NoError(t, db.Set(multi.ActiveKey(), u, pebble.Sync))
			require.NoError(t, db.Close())
			if tc.name != "missing" {
				hash := info.Hash()
				switch tc.name {
				case "different":
					hash = []byte("different")
				case "empty":
					hash = nil
				}
				consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
					require.NoError(t, states.SaveFinalizeBlockResponse(4, &abci.ResponseFinalizeBlock{AppHash: hash}))
				})
			}
			err = chooseStore(ctx, true)
			if tc.wantErr == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.wantErr)
				require.ErrorContains(t, err, "join the chain again")
			}
			require.Equal(t, tc.wantErr == "", ctx.Viper.GetBool(flatshadow.StoreFlag))
		})
	}
}

func TestEmptyFlatAfterJoin(t *testing.T) {
	ctx := flatNode(t, 4, 4, 0)
	ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
	ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
	ctx.Config.StateSync.Enable = true
	dir := ctx.Config.DBDir()
	require.NoError(t, os.Rename(filepath.Join(dir, "flat.db"), filepath.Join(dir, "original.db")))
	db, err := dbm.NewDB("flat", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	require.NoError(t, db.Close())
	require.ErrorContains(t, chooseStore(ctx, true), "join the chain again")
	require.NoDirExists(t, filepath.Join(dir, "flat-damaged.db"))
	require.NoDirExists(t, filepath.Join(dir, "application.db"))
	// Without a saved state, the first state sync may resume.
	require.NoError(t, os.Rename(filepath.Join(dir, "state.db"), filepath.Join(dir, "saved.db")))
	require.NoError(t, chooseStore(ctx, true))
	require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
}

func TestJoinedStoreVerification(t *testing.T) {
	ctx := flatNode(t, 4, 4, 0)
	ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
	ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
	dir := ctx.Config.DBDir()
	db, err := dbm.NewDB("flat", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	require.NoError(t, db.SetSync(multi.RestoredKey(), binary.BigEndian.AppendUint64(nil, 3)))
	require.NoError(t, db.Close())
	require.NoError(t, chooseStore(ctx, true))
	require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
	require.NoError(t, os.Link(filepath.Join(dir, "flat-store.used"), filepath.Join(dir, "flat-copy.differs")))
	require.ErrorContains(t, chooseStore(ctx, true), "join the chain again by state sync")
}

func markSwitched(t *testing.T, dir string, height uint64) {
	t.Helper()
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{})
	require.NoError(t, err)
	u := binary.BigEndian.AppendUint64(nil, height)
	require.NoError(t, db.Set(flat.MetaKey("switch/height"), u, pebble.Sync))
	require.NoError(t, db.Set(multi.ActiveKey(), u, pebble.Sync))
	require.NoError(t, db.Close())
}

func TestJoinedStoreRestart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		result string
	}{
		{"at restore", "restore"},
		{"matching", "matching"},
		{"missing", "missing"},
		{"different", "different"},
		{"switched", "switched"},
		{"locked", "locked"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := flatNode(t, 4, 3, 1)
			ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
			ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
			dir := ctx.Config.DBDir()
			mark := func(path string, height uint64, latest int64) []byte {
				db, err := pebble.Open(path, &pebble.Options{})
				require.NoError(t, err)
				require.NoError(t, db.Set(multi.RestoredKey(), binary.BigEndian.AppendUint64(nil, height), pebble.Sync))
				info, err := multi.NewStore(db, ctx.Logger).GetCommitInfo(latest)
				require.NoError(t, err)
				require.NoError(t, db.Close())
				return info.Hash()
			}
			restored := uint64(1)
			if tc.result == "restore" {
				restored = 4
			}
			var hash []byte
			if tc.result == "switched" {
				markSwitched(t, dir, 3)
			} else {
				hash = mark(filepath.Join(dir, "flat.db"), restored, 4)
			}
			if tc.result == "locked" {
				lock, err := dbm.NewDB("state", dbm.PebbleDBBackend, dir)
				require.NoError(t, err)
				err = chooseStore(ctx, true)
				require.NoError(t, lock.Close())
				require.Error(t, err)
				require.NotErrorIs(t, err, flatshadow.ErrCommitMismatch)
				require.NotContains(t, err.Error(), "join the chain again")
				require.Equal(t, [3]int64{4, 3, 4}, heights(t, ctx))
				return
			}
			if tc.result == "different" || tc.result == "matching" {
				if tc.result == "different" {
					hash = []byte("different")
				}
				consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
					require.NoError(t, states.SaveFinalizeBlockResponse(4, &abci.ResponseFinalizeBlock{AppHash: hash}))
				})
			}
			err := chooseStore(ctx, true)
			want := int64(4)
			if tc.result == "missing" || tc.result == "different" || tc.result == "switched" {
				require.ErrorContains(t, err, "join the chain again")
				require.False(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
				return
			}
			require.NoError(t, err)
			require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
			require.Equal(t, [3]int64{want, 3, 4}, heights(t, ctx))
		})
	}
}

func TestInterruptedIAVLCommit(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	hashes := map[int64][]byte{1: {1}, 2: {2}, 3: {3}}
	writeConsensus(t, ctx, hashes, 2, 1)
	check := func(hash []byte) error {
		return checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, hash, nil, nil)
	}
	require.Error(t, check(hashes[3]))
	consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
		require.NoError(t, states.SaveFinalizeBlockResponse(3, &abci.ResponseFinalizeBlock{AppHash: hashes[3]}))
	})
	require.ErrorContains(t, check(hashes[2]), "differs from saved FinalizeBlock")
	require.NoError(t, check(hashes[3]))
}

func TestInterruptedStoreRead(t *testing.T) {
	const chain = "nibiru-localnet-0"
	for _, key := range []string{"blockStore", "H:4"} {
		t.Run(key, func(t *testing.T) {
			ctx := flatNode(t, 4, 4, 0)
			db, err := dbm.NewDB("blockstore", dbm.PebbleDBBackend, ctx.Config.DBDir())
			require.NoError(t, err)
			require.NoError(t, db.SetSync([]byte(key), []byte{0xff}))
			require.NoError(t, db.Close())
			require.Error(t, checkImportSource(ctx.Config, chain, 4, []byte("source")))
			_, _, err = consensusTip(ctx.Config, chain, 3, []byte("source"))
			require.Error(t, err)
			require.NotErrorIs(t, err, flatshadow.ErrCommitMismatch)
			require.Error(t, checkFlatReplay(ctx.Config, chain, 4, nil, []byte("source"), nil))
		})
	}
}

func TestInterruptedOldStore(t *testing.T) {
	ctx := flatNode(t, 4, 4, 0)
	ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
	ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
	dir := ctx.Config.DBDir()
	markSwitched(t, dir, 3)
	var original []byte
	consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		original = bytes.Clone(state.AppHash)
		state.AppHash = []byte("different")
		require.NoError(t, states.Save(state))
	})
	lock, err := dbm.NewDB("application", dbm.PebbleDBBackend, dir)
	require.NoError(t, err)
	err = chooseStore(ctx, true)
	require.NoError(t, lock.Close())
	require.Error(t, err)
	require.NotContains(t, err.Error(), "join the chain again")
	// The retry must leave both original (different) commits untouched.
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	info, err := multi.NewStore(db, ctx.Logger).GetCommitInfo(4)
	require.NoError(t, err)
	require.Equal(t, original, info.Hash())
	require.NoError(t, db.Close())
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		require.EqualValues(t, 4, state.LastBlockHeight)
		require.EqualValues(t, 4, blocks.Height())
		require.Equal(t, []byte("different"), state.AppHash)
	})
	require.NoDirExists(t, filepath.Join(dir, "flat-rejected-active"))
}

// No U exists to replay when the predecessor halted at U-1. A state
// save one block behind requires the durable FinalizeBlock result.
func TestRecoveryBeforeUpgradeBlock(t *testing.T) {
	const chain = "nibiru-localnet-0"
	hashes := map[int64][]byte{1: {1}, 2: {2}, 3: {3}}
	for _, tip := range []int64{2, 3} {
		ctx := sdkserver.NewDefaultContext()
		ctx.Config.SetRoot(t.TempDir())
		ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
		writeConsensus(t, ctx, hashes, tip, 3-tip)
		check := func(hash []byte) error {
			return checkFlatReplay(ctx.Config, chain, 4, nil, hash, func() (tmproto.Header, error) { t.Fatal("no block to roll back"); return tmproto.Header{}, nil })
		}
		if tip == 2 {
			require.Error(t, check(hashes[3]))
			consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
				require.NoError(t, states.SaveFinalizeBlockResponse(3, &abci.ResponseFinalizeBlock{AppHash: hashes[3]}))
			})
		}
		require.Error(t, check(nil))
		require.Error(t, check(hashes[2]))
		require.NoError(t, check(hashes[3]))
		consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
			require.NoError(t, states.SaveFinalizeBlockResponse(4, &abci.ResponseFinalizeBlock{AppHash: []byte{4}}))
		})
		require.ErrorContains(t, check(hashes[3]), "saved result for missing upgrade block 4")
		// Leave only the indexed result at U.
		consensus(t, ctx.Config, func(_ *store.BlockStore, states sm.Store) {
			require.NoError(t, states.SaveFinalizeBlockResponse(5, &abci.ResponseFinalizeBlock{AppHash: []byte{5}}))
		})
		require.ErrorContains(t, check(hashes[3]), "saved result for missing upgrade block 4")
	}
}

// A lost CURRENT and manifest must never cause a writable open over old tables.
func TestMissingFlatDirectory(t *testing.T) {
	const (
		used    = "flat-store.used"
		owned   = "flat-shadow.owned"
		joining = "flat-store.joining"
		rebuild = "rebuild"
		rejoin  = "replay from 4 unavailable"
	)
	// U is 4. A snapshot leaves only the last block in this fixture.
	folders := []string{"empty", "LOCK", "OPTIONS", "tables"}
	all := append([]string{"missing"}, folders...)
	for _, tc := range []struct {
		name, marker string
		folders      []string
		app          bool
		tip          int64
		want         string
	}{
		{"empty pointer", used, []string{"CURRENT"}, true, 5, rebuild},
		{"first import", "", []string{"empty"}, true, 3, "direct"},
		{"no plan due", "", []string{"empty"}, true, 2, "iavl"},
		{"before U", used, all, true, 3, rebuild},
		{"after U", used, all, true, 5, rebuild},
		{"missing without source", used, []string{"missing"}, false, 3, "restore or mount it"},
		{"empty without source", used, folders, false, 3, "join the chain again by state sync"},
		{"snapshot at U", used, all, true, 5, rejoin},
		{"later snapshot", used, all, true, 6, rejoin},
		{"unfinished import", owned, all, true, 3, rebuild},
		{"lost used file", "", folders, true, 5, rebuild},
		{"lost used file after snapshot", "", folders, true, 5, rejoin},
		{"interrupted join", joining, []string{"missing", "empty", "LOCK"}, false, 0, "join"},
		{"disk missing", used, []string{"dangling"}, true, 5, "missing disk"},
		{"interrupted before U", used, []string{"interrupted"}, true, 3, rebuild},
		{"interrupted after U", used, []string{"interrupted"}, true, 5, rebuild},
		{"interrupted at snapshot", used, []string{"interrupted"}, true, 5, rejoin},
		{"interrupted after snapshot", used, []string{"interrupted"}, true, 6, rejoin},
	} {
		for _, kind := range tc.folders {
			t.Run(tc.name+"/"+kind, func(t *testing.T) {
				ctx, hashes := activationSource(t, min(3, tc.tip))
				ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
				ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
				ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
				dir := ctx.Config.DBDir()
				path := filepath.Join(dir, "flat.db")
				old := filepath.Join(dir, "application.db")
				damaged := filepath.Join(dir, "flat-damaged.db")
				if !tc.app {
					require.NoError(t, os.Rename(old, old+".away"))
				}
				if tc.marker != "" {
					require.NoError(t, os.WriteFile(filepath.Join(dir, tc.marker), nil, 0600))
				}
				for h := int64(4); h <= tc.tip; h++ {
					hashes[h] = []byte{byte(h)}
				}
				if tc.tip > 0 {
					writeConsensus(t, ctx, hashes, tc.tip, 0)
				} else {
					ctx.Config.StateSync.Enable = true
				}
				if tc.want == rejoin {
					consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
						state, err := states.Load()
						require.NoError(t, err)
						_, _, err = blocks.PruneBlocks(tc.tip, state)
						require.NoError(t, err)
						require.Equal(t, tc.tip, blocks.Base())
					})
				}
				prepareFlatDirectory(t, dir, tc.marker, kind)
				for range 2 {
					err := chooseStore(ctx, true)
					if kind == "dangling" {
						require.ErrorContains(t, err, tc.want)
						target, err := os.Readlink(path)
						require.NoError(t, err)
						require.Equal(t, old+".absent", target)
						require.NoDirExists(t, damaged)
						continue
					}
					switch tc.want {
					case "direct":
						require.NoError(t, err)
						require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
						db, err := pebble.Open(path, &pebble.Options{ReadOnly: true})
						require.NoError(t, err)
						pending, err := prune.PendingComparison(db)
						require.NoError(t, err)
						require.EqualValues(t, 3, pending)
						require.NoError(t, db.Close())
					case "iavl":
						require.NoError(t, err)
						require.False(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
						require.DirExists(t, path)
						require.NoFileExists(t, filepath.Join(path, "CURRENT"))
						require.NoFileExists(t, filepath.Join(dir, used))
						require.NoDirExists(t, damaged)
					case rebuild, "join":
						require.NoError(t, err)
						require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
						if tc.marker == "" {
							require.FileExists(t, filepath.Join(dir, used), "restart before OpenStore must still know this is a repair")
						}
						if tc.want == "join" {
							require.NoDirExists(t, old)
							require.FileExists(t, filepath.Join(dir, joining))
						} else {
							require.FileExists(t, filepath.Join(path, "CURRENT"))
						}
					default:
						require.ErrorContains(t, err, tc.want)
						if kind == "interrupted" {
							require.DirExists(t, damaged)
						} else {
							require.NoDirExists(t, damaged)
						}
						require.NoFileExists(t, filepath.Join(path, "CURRENT"))
						if kind == "missing" {
							require.NoDirExists(t, path)
						}
						if !tc.app {
							require.NoDirExists(t, old)
							continue
						}
						require.ErrorContains(t, err, "join the chain again")
						source, err := flatshadow.OpenFrozen(dir)
						require.NoError(t, err)
						info, err := rootmulti.NewStore(source, ctx.Logger).GetCommitInfo(3)
						require.NoError(t, err)
						require.Equal(t, hashes[3], info.Hash())
						require.NoError(t, source.Close())
					}
				}
				if kind == "tables" && tc.marker == "" && tc.want == rebuild {
					tables, err := filepath.Glob(filepath.Join(damaged, "*.sst"))
					require.NoError(t, err)
					require.NotEmpty(t, tables)
				}
			})
		}
	}
}

func prepareFlatDirectory(t *testing.T, dir, marker, kind string) {
	t.Helper()
	path := filepath.Join(dir, "flat.db")
	old := filepath.Join(dir, "application.db")
	damaged := filepath.Join(dir, "flat-damaged.db")
	switch kind {
	case "missing":
		if marker == "flat-store.used" {
			adopted, err := flatshadow.OwnsStore(dir)
			require.False(t, adopted)
			require.ErrorContains(t, err, "restore or mount it")
		}
	case "dangling":
		require.NoError(t, os.Symlink(old+".absent", path))
	case "repair":
		require.NoError(t, os.Mkdir(path, 0700))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "flat-shadow.owned"), nil, 0600))
		fallthrough
	case "interrupted":
		require.NoError(t, os.Mkdir(damaged, 0700))
	case "tables":
		db, err := pebble.Open(path, nil)
		require.NoError(t, err)
		require.NoError(t, db.Set([]byte("leftover"), []byte("table"), pebble.Sync))
		require.NoError(t, db.Flush())
		require.NoError(t, db.Close())
		for _, pattern := range []string{"CURRENT", "MANIFEST-*"} {
			files, err := filepath.Glob(filepath.Join(path, pattern))
			require.NoError(t, err)
			require.NotEmpty(t, files)
			for _, file := range files {
				require.NoError(t, os.Remove(file))
			}
		}
	default:
		require.NoError(t, os.Mkdir(path, 0700))
		if kind != "empty" {
			require.NoError(t, os.WriteFile(filepath.Join(path, kind), nil, 0600))
		}
	}
}

// chooseStore runs before the signer starts. Check the receipt at this
// boundary so a later background comparison cannot make a repair pass.
func requireStartupComparison(t *testing.T, dir string, height int64, hash []byte, direct bool) {
	t.Helper()
	db, err := pebble.Open(filepath.Join(dir, "flat.db"), &pebble.Options{ReadOnly: true})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	pending, err := prune.PendingComparison(db)
	require.NoError(t, err)
	passed, err := prune.ComparisonPassed(db, height, hash)
	require.NoError(t, err)
	if direct {
		require.Equal(t, height, pending)
		require.False(t, passed)
		return
	}
	require.Zero(t, pending, "repair deferred the comparison past startup")
	require.True(t, passed, "no comparison receipt for the retained IAVL commit")
}

// Consensus has committed past U. Losing the used marker cannot turn a
// rebuild from the retained U-1 into the first handoff.
func TestComparisonBeforeReplay(t *testing.T) {
	const u = 4
	for _, tc := range []struct {
		name     string
		marker   bool
		missing  bool
		isolated bool
	}{
		{name: "broken table with marker", marker: true},
		{name: "broken table without marker"},
		{name: "missing store without marker", missing: true},
		{name: "restart after isolation", isolated: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, hashes := activationSource(t, u-1)
			var events bytes.Buffer
			ctx.Logger = log.NewTMJSONLoggerNoTS(&events)
			ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
			ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
			ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
			hashes[u], hashes[u+1] = []byte{4}, []byte{5}
			writeConsensus(t, ctx, hashes, u+1, 0)
			dir := ctx.Config.DBDir()
			if tc.marker {
				require.NoError(t, os.WriteFile(filepath.Join(dir, "flat-store.used"), nil, 0600))
			}
			if !tc.missing {
				path := filepath.Join(dir, "flat.db")
				db, err := pebble.Open(path, nil)
				require.NoError(t, err)
				require.NoError(t, db.Set([]byte("record"), []byte("value"), pebble.Sync))
				require.NoError(t, db.Flush())
				require.NoError(t, db.Close())
				tables, err := filepath.Glob(filepath.Join(path, "*.sst"))
				require.NoError(t, err)
				require.Len(t, tables, 1)
				require.NoError(t, os.Truncate(tables[0], 1))
				if tc.isolated {
					// Disk state after preserveCopy(false), before the next import.
					saved := filepath.Join(dir, "flat-rejected")
					require.NoError(t, os.Mkdir(saved, 0700))
					require.NoError(t, os.Rename(path, filepath.Join(saved, "flat.db")))
				}
			}
			require.NoError(t, chooseStore(ctx, true))
			require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
			requireStartupComparison(t, dir, u-1, hashes[u-1], false)
			require.Contains(t, events.String(), "importing the stopped application again")
			require.Contains(t, events.String(), `"reason":`)
			require.Contains(t, events.String(), "previously released IAVL heights may be unavailable after repair")
			require.NotContains(t, events.String(), "set aside unused flat files")
		})
	}
}

// BFT persists U before it calls the app. That is a fresh handoff with
// either a missing or an empty directory if U has no execution result.
// A committed node can already have discarded the result for U.
func TestStoredUpgradeBlock(t *testing.T) {
	const u = 4
	for _, tc := range []struct {
		name                       string
		tip                        int64
		discard, indexOnly, direct bool
	}{
		{"block only", 3, false, false, true},
		{"block only missing directory", 3, false, false, true},
		{"before block missing directory", 3, false, false, true},
		{"saved result missing directory", 3, true, false, false},
		{"last result only", 3, true, false, false},
		{"indexed result only", 3, false, true, false},
		{"committed without result", 4, false, false, false},
		{"later with discarded results", 5, true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, hashes := activationSource(t, u-1)
			var events bytes.Buffer
			ctx.Logger = log.NewTMJSONLoggerNoTS(&events)
			ctx.Viper.Set(flags.FlagHome, ctx.Config.RootDir)
			ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
			ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
			dir := ctx.Config.DBDir()
			missing := strings.HasSuffix(tc.name, "missing directory")
			if !missing {
				require.NoError(t, os.Mkdir(filepath.Join(dir, "flat.db"), 0700))
			}
			hashes[4], hashes[5] = []byte{4}, []byte{5}
			unfinished := max(0, u-tc.tip)
			if tc.name == "before block missing directory" {
				unfinished = 0
			}
			writeConsensus(t, ctx, hashes, tc.tip, unfinished)
			if tc.discard || tc.indexOnly {
				db, err := dbm.NewDB("state", dbm.PebbleDBBackend, dir)
				require.NoError(t, err)
				states := sm.NewStore(db, sm.StoreOptions{DiscardABCIResponses: tc.discard})
				for h := int64(u); h <= max(u, tc.tip); h++ {
					require.NoError(t, states.SaveFinalizeBlockResponse(h, &abci.ResponseFinalizeBlock{AppHash: hashes[h]}))
				}
				if tc.indexOnly {
					// Simulate interruption between the two writes.
					require.NoError(t, db.DeleteSync([]byte("lastABCIResponseKey")))
				}
				require.NoError(t, db.Close())
			}
			require.NoError(t, chooseStore(ctx, true))
			require.True(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
			requireStartupComparison(t, dir, u-1, hashes[u-1], tc.direct)
			const comparison = "comparing flat and IAVL store summaries"
			if tc.direct {
				require.NotContains(t, events.String(), comparison)
				require.Contains(t, events.String(), `"mode":"first"`)
				require.NotContains(t, events.String(), "--flat-shadow")
				if !missing {
					require.Contains(t, events.String(), `"reason":`)
				}
				require.NotContains(t, events.String(), "importing the stopped application again")
				require.NotContains(t, events.String(), "previously released IAVL heights")
				require.NoFileExists(t, filepath.Join(dir, "flat-store.used"))
			} else {
				require.Contains(t, events.String(), comparison)
				// Only isolating an existing directory marks it during selection.
				// With no directory the store marks itself when opened.
				if !missing {
					require.FileExists(t, filepath.Join(dir, "flat-store.used"))
				}
			}
		})
	}
}
