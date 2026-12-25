//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package server

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	bftconsensus "github.com/NibiruChain/nibiru/v2/bft/consensus"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

func TestActivationReplayCallback(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	dir := filepath.Join(ctx.Config.RootDir, "data")
	open := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, dir) }
	db, err := open()
	require.NoError(t, err)
	node, _ := testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	hashes := map[int64][]byte{}
	server := node.ABCIServer()
	for h := int64(1); h <= 3; h++ {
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
	// Simulate the predecessor committing U without the flat handler.
	hashes[4] = node.CommitMultiStore().Commit().Hash
	require.NoError(t, db.Close())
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
}

// A node that joined from a snapshot at U-1 never stored that block. If its
// predecessor ran U on IAVL, startup must still make block U pending again.
func TestActivationWithoutParentBlock(t *testing.T) {
	for _, tc := range []struct {
		name                       string
		parent, backup             bool // block U-1 is stored; application.db ends at U-1
		noHistory, differentHeader bool
		comparison                 bool
		err                        string
	}{
		{name: "parent stored", parent: true},
		{name: "joined at U-1"},
		{name: "joined, application backup", backup: true},
		{name: "joined, comparison at U", backup: true, comparison: true},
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
					if h == 3 {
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
				require.NoError(t, states.Save(after.state))
			})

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
					require.Equal(t, after.state.Bytes(), got.Bytes(), "a refused repair changes nothing")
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
