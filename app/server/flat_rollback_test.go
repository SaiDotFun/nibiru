//go:build pebbledb

package server

import (
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// flatApp is a BaseApp with one store. The embedded interface is nil.
type flatApp struct {
	types.Application
	base *baseapp.BaseApp
	key  *storetypes.KVStoreKey
}

func (a flatApp) GetBaseApp() *baseapp.BaseApp                  { return a.base }
func (a flatApp) CommitMultiStore() storetypes.CommitMultiStore { return a.base.CommitMultiStore() }

func newFlatApp(logger log.Logger, db dbm.DB, _ io.Writer, _ types.AppOptions) types.Application {
	option, err := flatshadow.StoreOption(db, logger)
	if err != nil {
		panic(err)
	}
	a := flatApp{
		base: baseapp.NewBaseApp("flat", logger, dbm.NewMemDB(), nil, option),
		key:  storetypes.NewKVStoreKey("a"),
	}
	a.base.MountStores(a.key)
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
	hashes := map[int64][]byte{}
	for h := int64(1); h <= appTip; h++ {
		header := tmproto.Header{Height: h, Time: time.Unix(h, 0).UTC()}
		a.base.BeginBlock(sdk.RequestBeginBlock{Header: header})
		a.base.NewContext(false, header).KVStore(a.key).Set([]byte("height"), []byte{byte(h)})
		a.base.Commit()
		hashes[h] = a.base.LastCommitID().Hash
	}
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())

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
	return ctx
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
		"the first block has no -1":                 {appTip: 1, tip: 1, want: [3]int64{1, 1, 1}, err: "invalid rollback height"},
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
