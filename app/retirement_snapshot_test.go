package app_test

import (
	"crypto/sha256"
	"encoding/json"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Start with synthetic legacy trees and a real upgrade X contract. A joining node receives
// only snapshot chunks, with no genesis initialization or shared Wasm files.
func TestRetirementSnapshot(t *testing.T) {
	open := func(db tmdb.DB, home string) *app.NibiruApp {
		t.Helper()
		store, err := snapshots.NewStore(tmdb.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		return app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.NewAppOptionsWithFlagHome(home),
			baseapp.SetSnapshot(store, snapshottypes.NewSnapshotOptions(0, 2)))
	}
	sourceDB, sourceHome := tmdb.NewMemDB(), t.TempDir()
	src := app.NewNibiruApp(log.NewNopLogger(), sourceDB, nil, false, sims.NewAppOptionsWithFlagHome(sourceHome))
	retire := upgrades.NewVanillaUpgrade("test-detach")
	retire.StoreUpgrades.Deleted = []string{"authz", "devgas", "feeibc"}
	for _, name := range retire.StoreUpgrades.Deleted {
		key := storetypes.NewKVStoreKey(name)
		src.CommitMultiStore().MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, src.LoadLatestVersion())
	gen := src.DefaultGenesis()
	testapp.SetDefaultSudoGenesis(gen)
	gen, err := testapp.GenesisStateWithSingleValidator(src.AppCodec(), gen)
	require.NoError(t, err)
	bz, err := json.Marshal(gen)
	require.NoError(t, err)
	header := tmproto.Header{Height: 1, Time: time.Unix(1800000000, 0).UTC()}
	src.InitChain(abci.RequestInitChain{Time: header.Time, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: bz})
	src.BeginBlock(sdk.RequestBeginBlock{Header: header})
	plan := upgradetypes.Plan{Name: retire.UpgradeName, Height: 2}
	ctx := src.NewContext(false, header)
	require.NoError(t, src.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	src.EndBlock(sdk.RequestEndBlock{Height: header.Height})
	src.Commit()
	require.NoError(t, src.UpgradeKeeper.DumpUpgradeInfoToDisk(plan.Height, plan))

	previous := app.Upgrades
	defer func() { app.Upgrades = previous }()
	app.Upgrades = append([]upgrades.Upgrade{retire}, previous...)
	header.AppHash = src.LastCommitID().Hash
	header.Height++
	header.Time = header.Time.Add(time.Second)
	src = open(sourceDB, sourceHome)
	src.BeginBlock(sdk.RequestBeginBlock{Header: header})
	src.EndBlock(sdk.RequestEndBlock{Height: header.Height})
	src.Commit()
	require.Equal(t, plan.Height, src.UpgradeKeeper.GetDoneHeight(src.NewUncachedContext(true, header), plan.Name))
	commit := src.LastCommitID()
	snapshot, err := src.SnapshotManager().Create(uint64(commit.Version))
	require.NoError(t, err)
	require.Positive(t, snapshot.Chunks)
	t.Logf("snapshot height %d, format %d, chunks %d", snapshot.Height, snapshot.Format, snapshot.Chunks)

	db, home := tmdb.NewMemDB(), t.TempDir()
	dst := open(db, home)
	require.NoError(t, dst.SnapshotManager().Restore(*snapshot))
	for i := uint32(0); i < snapshot.Chunks; i++ {
		chunk, err := src.SnapshotManager().LoadChunk(snapshot.Height, snapshot.Format, i)
		require.NoError(t, err)
		done, err := dst.SnapshotManager().RestoreChunk(chunk)
		require.NoError(t, err)
		require.Equal(t, i+1 == snapshot.Chunks, done)
	}

	expected := queryUpgradeSnapshot(t, src, src.NewUncachedContext(true, header))
	check := func(a *app.NibiruApp) {
		t.Helper()
		require.Equal(t, commit, a.LastCommitID())
		for _, key := range a.GetStoreKeys() {
			require.NotContains(t, []string{"feeibc", "devgas", "authz"}, key.Name())
		}
		ctx := a.NewUncachedContext(true, header)
		count := 0
		a.WasmKeeper.IterateCodeInfos(ctx, func(id uint64, info wasmtypes.CodeInfo) bool {
			code, err := a.WasmKeeper.GetByteCode(ctx, id)
			require.NoError(t, err)
			hash := sha256.Sum256(code)
			require.Equal(t, info.CodeHash, hash[:])
			count++
			return false
		})
		require.GreaterOrEqual(t, count, 2)
		t.Logf("verified %d restored Wasm code checksums", count)
		require.Equal(t, expected, queryUpgradeSnapshot(t, a, ctx))
	}
	check(dst)
	restarted := open(db, home)
	check(restarted)

	// Both copies must agree on the next block as well as the imported hash.
	header.Height++
	header.Time = header.Time.Add(time.Second)
	header.AppHash = commit.Hash
	for _, a := range []*app.NibiruApp{src, restarted} {
		a.BeginBlock(sdk.RequestBeginBlock{Header: header})
		a.EndBlock(sdk.RequestEndBlock{Height: header.Height})
		a.Commit()
	}
	require.Equal(t, src.LastCommitID(), restarted.LastCommitID())
}
