//go:build pebbledb

package server

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	bftconsensus "github.com/NibiruChain/nibiru/v2/bft/consensus"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtstore "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/store"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// flatApp is a BaseApp with one store of its own. The embedded interface is nil.
type flatApp struct {
	types.Application
	base *baseapp.BaseApp
	key  *storetypes.KVStoreKey
}

func (a flatApp) GetBaseApp() *baseapp.BaseApp                  { return a.base }
func (a flatApp) CommitMultiStore() storetypes.CommitMultiStore { return a.base.CommitMultiStore() }

// planStores are the stores in which a live switch looks for a planned upgrade.
func planStores() []storetypes.StoreKey {
	return []storetypes.StoreKey{
		storetypes.NewKVStoreKey(upgradetypes.StoreKey), storetypes.NewKVStoreKey(wasmtypes.StoreKey),
	}
}

func newFlatApp(logger log.Logger, db dbm.DB, _ io.Writer, _ types.AppOptions) types.Application {
	option, err := flatshadow.StoreOption(db, logger)
	if err != nil {
		panic(err)
	}
	a := flatApp{
		base: baseapp.NewBaseApp("flat", logger, dbm.NewMemDB(), nil, option),
		key:  storetypes.NewKVStoreKey("a"),
	}
	a.base.MountStores(append(planStores(), a.key)...)
	if err := a.base.LoadLatestVersion(); err != nil {
		panic(err)
	}
	return a
}

// flatNode is a stopped node: a flat store at height appTip, and consensus at
// height tip. The block store is ahead by unfinished blocks.
func flatNode(t *testing.T, appTip, tip, unfinished int64) *sdkserver.Context {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	data := filepath.Join(ctx.Config.RootDir, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(data, "flat-store.used"), nil, 0o600))

	db, err := dbm.NewDB("flat", dbm.PebbleDBBackend, data)
	require.NoError(t, err)
	a := newFlatApp(ctx.Logger, db, nil, nil).(flatApp)
	hashes := a.run(appTip)
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
	writeConsensus(t, ctx, hashes, tip, unfinished)
	return ctx
}

// run commits blocks 1 to tip and returns their app hashes.
func (a flatApp) run(tip int64) map[int64][]byte {
	hashes := map[int64][]byte{}
	for h := int64(1); h <= tip; h++ {
		header := tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()}
		a.base.BeginBlock(sdk.RequestBeginBlock{Header: header})
		a.base.NewContext(false, header).KVStore(a.key).Set([]byte("height"), []byte{byte(h)})
		a.base.Commit()
		hashes[h] = a.base.LastCommitID().Hash
	}
	return hashes
}

func writeConsensus(t *testing.T, ctx *sdkserver.Context, hashes map[int64][]byte, tip, unfinished int64) {
	pub := ed25519.GenPrivKey().PubKey()
	genesis := &cmttypes.GenesisDoc{
		ChainID: "nibiru-localnet-0", GenesisTime: time.Unix(0, 0).UTC(),
		Validators: []cmttypes.GenesisValidator{{Address: pub.Address(), PubKey: pub, Power: 1}},
	}
	require.NoError(t, genesis.ValidateAndComplete())
	state, err := sm.MakeGenesisState(genesis)
	require.NoError(t, err)
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		require.NoError(t, states.Save(state))
		commit := &cmttypes.Commit{}
		for h := int64(1); h <= tip+unfinished; h++ {
			block, err := state.MakeBlock(h, nil, commit, nil, pub.Address())
			require.NoError(t, err)
			parts, err := block.MakePartSet(cmttypes.BlockPartSizeBytes)
			require.NoError(t, err)
			id := cmttypes.BlockID{Hash: block.Hash(), PartSetHeader: parts.Header()}
			commit = &cmttypes.Commit{Height: h, BlockID: id, Signatures: []cmttypes.CommitSig{{
				BlockIDFlag: cmttypes.BlockIDFlagCommit, ValidatorAddress: pub.Address(),
				Timestamp: time.Unix(h, 0).UTC(), Signature: []byte("signature"),
			}}}
			blocks.SaveBlock(block, parts, commit)
			state = state.Copy()
			state.LastBlockHeight, state.LastBlockID, state.LastBlockTime = h, id, block.Time
			state.LastValidators, state.AppHash = state.Validators.Copy(), hashes[h]
			if h <= tip {
				require.NoError(t, states.Save(state))
			}
		}
	})
}

func consensus(t *testing.T, cfg *cmtcfg.Config, use func(*store.BlockStore, sm.Store)) {
	t.Helper()
	open := func(name string) dbm.DB {
		db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: name, Config: cfg})
		require.NoError(t, err)
		return db
	}
	blocks, states := open("blockstore"), open("state")
	use(store.NewBlockStore(blocks), sm.NewStore(states, sm.StoreOptions{}))
	require.NoError(t, blocks.Close())
	require.NoError(t, states.Close())
}

// heights are those of the application, the consensus state and the last block.
func heights(t *testing.T, ctx *sdkserver.Context) (got [3]int64) {
	t.Helper()
	db, err := flatshadow.OpenStore(filepath.Join(ctx.Config.RootDir, "data"), false, ctx.Logger)
	require.NoError(t, err)
	a := newFlatApp(ctx.Logger, db, nil, nil).(flatApp)
	id := a.base.LastCommitID()
	got[0] = id.Version
	require.Equal(t, []byte{byte(id.Version)}, a.CommitMultiStore().GetCommitKVStore(a.key).Get([]byte("height")))
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		if id.Version == state.LastBlockHeight {
			require.Equal(t, id.Hash, state.AppHash)
		}
		got[1], got[2] = state.LastBlockHeight, blocks.Height()
	})
	return got
}

func TestRollbackOnTheFlatStore(t *testing.T) {
	for name, tc := range map[string]struct {
		appTip, tip, unfinished int64
		hard                    bool
		want                    [3]int64
		err                     string
	}{
		"soft":                {appTip: 4, tip: 4, want: [3]int64{3, 3, 4}},
		"hard":                {appTip: 4, tip: 4, hard: true, want: [3]int64{3, 3, 3}},
		"an unfinished block": {appTip: 4, tip: 4, unfinished: 1, want: [3]int64{4, 4, 5}},
		"an unfinished block, committed by the app": {appTip: 5, tip: 4, unfinished: 1, hard: true, want: [3]int64{4, 4, 4}},
		"after an interrupted one":                  {appTip: 3, tip: 4, want: [3]int64{3, 3, 4}},
		"a height the store lacks":                  {appTip: 2, tip: 4, want: [3]int64{2, 4, 4}, err: "nothing was rolled back in consensus"},
		"the first block has no -1":                 {appTip: 1, tip: 1, want: [3]int64{1, 1, 1}, err: "block at height 0 not found"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := flatNode(t, tc.appTip, tc.tip, tc.unfinished)
			data := filepath.Join(ctx.Config.RootDir, "data")
			err := rollbackFlat(ctx, newFlatApp, data, tc.hard)
			if tc.err == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.err)
			}
			require.Equal(t, tc.want, heights(t, ctx))
			require.NoDirExists(t, filepath.Join(data, "application.db"))
		})
	}
}

// newAnyApp chooses the store as nibid does.
func newAnyApp(logger log.Logger, db dbm.DB, w io.Writer, opts types.AppOptions) types.Application {
	if flat, _ := opts.Get(flatshadow.StoreFlag).(bool); flat {
		return newFlatApp(logger, db, w, opts)
	}
	a := flatApp{base: baseapp.NewBaseApp("iavl", logger, db, nil), key: storetypes.NewKVStoreKey("a")}
	a.base.MountStores(append(planStores(), a.key)...)
	if err := a.base.LoadLatestVersion(); err != nil {
		panic(err)
	}
	return a
}

// switchedNode was killed after the live switch at height 5 was recorded and
// before it opened flat.db. application.db and consensus are at height 4.
func switchedNode(t *testing.T) *sdkserver.Context {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
	ctx.Viper.Set("home", ctx.Config.RootDir)
	data := filepath.Join(ctx.Config.RootDir, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	openApp := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, data) }
	db, err := openApp()
	require.NoError(t, err)
	hashes := newAnyApp(ctx.Logger, db, nil, ctx.Viper).(flatApp).run(4)
	require.NoError(t, db.Close())
	writeConsensus(t, ctx, hashes, 4, 0)

	flat, err := flatshadow.ChooseStore(t.Context(), data, 5, false, openApp, ctx.Logger)
	require.NoError(t, err)
	require.True(t, flat)
	require.NoFileExists(t, filepath.Join(data, "flat-store.used"), "it comes with the first start")
	return ctx
}

// Rolling back the old application.db here would leave flat.db a block ahead of
// the block store, and the node could not start again.
func TestCommandsRefuseAnUnfinishedSwitch(t *testing.T) {
	export := func(
		log.Logger, dbm.DB, io.Writer, int64, bool, []string, types.AppOptions, []string,
	) (types.ExportedApp, error) {
		panic("application.db was opened")
	}
	for _, name := range []string{"rollback", "export", "prune", "tendermint bootstrap-state"} {
		t.Run(name, func(t *testing.T) {
			ctx := switchedNode(t)
			require.NoError(t, os.MkdirAll(filepath.Dir(ctx.Config.GenesisFile()), 0o755))
			require.NoError(t, (&cmttypes.GenesisDoc{ChainID: "nibiru-localnet-0"}).SaveAs(ctx.Config.GenesisFile()))
			cmd := nodeCommand(t, name, newAnyApp, export)
			if cmd.Flags().Lookup("home") != nil {
				require.NoError(t, cmd.Flags().Set("home", ctx.Config.RootDir))
			}
			if name == "rollback" {
				require.NoError(t, cmd.Flags().Set("hard", "true"))
			}
			cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
			err := cmd.RunE(cmd, nil)
			require.Equal(t, [3]int64{4, 4, 4}, heights(t, ctx), "application, consensus state, last block")
			if name == "rollback" {
				// It works on flat.db, which has nothing below the last IAVL block.
				require.ErrorContains(t, err, "nothing was rolled back in consensus")
			} else {
				require.ErrorContains(t, err, "does not support the flat store yet")
			}
		})
	}
}

// bootstrap-state leaves heights without blocks, which consensus cannot roll
// back. The application must stay too, or the node cannot start again.
func TestRollbackAfterBootstrapState(t *testing.T) {
	ctx := flatNode(t, 4, 4, 0)
	require.NoError(t, os.RemoveAll(filepath.Join(ctx.Config.DBDir(), "blockstore.db")))
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "blockstore", Config: ctx.Config})
	require.NoError(t, err)
	store.SaveBlockStoreState(&cmtstore.BlockStoreState{Base: 4, Height: 4}, db)
	require.NoError(t, db.Close())

	for _, hard := range []bool{false, true} {
		err := rollbackFlat(ctx, newFlatApp, filepath.Join(ctx.Config.RootDir, "data"), hard)
		require.ErrorContains(t, err, "nothing was rolled back: block at height 3 not found")
		got := heights(t, ctx)
		require.Equal(t, [3]int64{4, 4, 4}, got)
		consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
			state, err := states.Load()
			require.NoError(t, err)
			conns := proxy.NewAppConns(proxy.NewLocalClientCreator(abci.NewBaseApplication()), proxy.NopMetrics())
			require.NoError(t, conns.Start())
			defer func() { require.NoError(t, conns.Stop()) }()
			start := bftconsensus.NewHandshaker(states, state, blocks, &cmttypes.GenesisDoc{InitialHeight: 1})
			_, err = start.ReplayBlocks(state, state.AppHash, got[0], conns)
			require.NoError(t, err, "the node starts")
		})
	}
}

func TestRestorePendingUpgrade(t *testing.T) {
	for _, extra := range []int64{0, 1} {
		ctx := flatNode(t, 4, 4, extra)
		consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
			state, err := states.Load()
			require.NoError(t, err)
			before := blocks.LoadBlockMeta(4).Header.AppHash
			stale := state.AppHash
			id := blocks.LoadBlockMeta(4).BlockID
			require.Error(t, restorePendingUpgrade(blocks, states, state, 4, []byte("wrong"), stale))
			require.Error(t, restorePendingUpgrade(blocks, states, state, 4, before, []byte("wrong")))
			err = restorePendingUpgrade(blocks, states, state, 4, before, stale)
			if extra > 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			got, err := states.Load()
			require.NoError(t, err)
			require.Equal(t, int64(4)+extra, blocks.Height())
			require.True(t, blocks.LoadBlockMeta(4).BlockID.Equals(id))
			if extra > 0 {
				require.Equal(t, int64(4), got.LastBlockHeight)
				return
			}
			require.Equal(t, int64(3), got.LastBlockHeight)
			require.Equal(t, []byte(before), got.AppHash)
			require.NoError(t, restorePendingUpgrade(blocks, states, got, 4, before, stale))
		})
	}
}

func TestReplayRestoredSource(t *testing.T) {
	for _, name := range []string{"ordinary", "partial", "mismatch", "later", "already-flat"} {
		t.Run(name, func(t *testing.T) {
			tip := int64(4)
			if name == "ordinary" {
				tip = 3
			}
			if name == "later" {
				tip = 5
			}
			ctx := flatNode(t, 3, tip, 0)
			var before, stale []byte
			consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
				state, err := states.Load()
				require.NoError(t, err)
				before = state.AppHash
				if tip == 3 {
					return
				}
				before = blocks.LoadBlockMeta(4).Header.AppHash
				state.AppHash = []byte("committed")
				require.NoError(t, states.Save(state))
				response := state.AppHash
				if name == "mismatch" {
					response = []byte("other")
				}
				if name == "later" || name == "already-flat" {
					stale = []byte("previous IAVL")
				}
				require.NoError(t, states.SaveFinalizeBlockResponse(tip, &abci.ResponseFinalizeBlock{AppHash: response}))
			})
			err := checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, before, stale)
			if name == "mismatch" {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			want := tip
			if name == "partial" {
				want = 3
			}
			require.Equal(t, [3]int64{3, want, tip}, heights(t, ctx))
		})
	}
}

func TestReplayBeforeUpgrade(t *testing.T) {
	for _, snapshot := range []bool{false, true} {
		tip := int64(2)
		if snapshot {
			tip = 3
		}
		ctx := flatNode(t, 3, tip, 3-tip)
		var before []byte
		consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
			state, err := states.Load()
			require.NoError(t, err)
			before = state.AppHash
			if !snapshot {
				before = []byte("app committed U-1")
			}
		})
		path := filepath.Join(ctx.Config.DBDir(), "blockstore.db")
		if snapshot {
			require.NoError(t, os.Rename(path, path+".saved"))
		}
		require.NoError(t, checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, before, nil))
		if snapshot {
			require.NoDirExists(t, path)
			require.NoError(t, os.Rename(path+".saved", path))
		}
		require.Equal(t, [3]int64{3, tip, 3}, heights(t, ctx))
		require.Error(t, checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, nil, nil), "an active store still needs replay blocks")
	}
}

func TestReplayWithSuccessor(t *testing.T) {
	ctx := flatNode(t, 3, 4, 1)
	var before, stale []byte
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		before = blocks.LoadBlockMeta(4).Header.AppHash
		stale = []byte("retained IAVL result")
		state.AppHash = stale
		require.NoError(t, states.Save(state))
	})
	err := checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, before, stale)
	require.ErrorContains(t, err, "cannot restore pending upgrade 4 with block tip 5")
	require.Equal(t, [3]int64{3, 4, 5}, heights(t, ctx))
}

func TestReplayFlatResultWithSuccessor(t *testing.T) {
	ctx := flatNode(t, 4, 4, 1)
	var before []byte
	consensus(t, ctx.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		before = blocks.LoadBlockMeta(4).Header.AppHash
		require.Equal(t, state.AppHash, []byte(blocks.LoadBlockMeta(5).Header.AppHash))
		require.NoError(t, states.SaveFinalizeBlockResponse(4, &abci.ResponseFinalizeBlock{AppHash: state.AppHash}))
	})
	// Model rebuilding the app from its U-1 backup.
	require.NoError(t, rollbackFlatApp(ctx, newFlatApp, filepath.Join(ctx.Config.RootDir, "data"), 3))
	require.NoError(t, checkFlatReplay(ctx.Config, "nibiru-localnet-0", 4, before, nil))
	require.Equal(t, [3]int64{3, 4, 5}, heights(t, ctx))
}
