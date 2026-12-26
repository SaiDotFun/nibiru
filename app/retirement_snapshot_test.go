package app_test

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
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
	"github.com/NibiruChain/nibiru/v2/x/upgrade"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Start with synthetic legacy trees and a real upgrade X contract. A joining node receives
// only snapshot chunks, with no genesis initialization or shared Wasm files.
func TestRetirementSnapshotWithUpgradeMigration(t *testing.T) {
	rehearseRetirement(t, tmdb.NewMemDB(), t.TempDir())
}

// Return the upgraded node and an independent IAVL control restored from its snapshot.
func rehearseRetirement(t *testing.T, sourceDB tmdb.DB, sourceHome string) (*app.NibiruApp, *app.NibiruApp, tmproto.Header) {
	t.Helper()
	// Keep the IAVL snapshot control independent of the public flat switch.
	saved := app.Upgrades
	app.Upgrades = slices.Clone(saved)
	defer func() { app.Upgrades = saved }()
	for i, u := range app.Upgrades {
		if u.UpgradeName == upgrades.Upgrade3_0_0.UpgradeName {
			app.Upgrades[i].FlatStore = nil
		}
	}
	open := func(db tmdb.DB, home string) *app.NibiruApp {
		t.Helper()
		store, err := snapshots.NewStore(tmdb.NewMemDB(), t.TempDir())
		require.NoError(t, err)
		return app.NewNibiruApp(log.NewNopLogger(), db, nil, true, retirementOptions(home),
			baseapp.SetSnapshot(store, snapshottypes.NewSnapshotOptions(0, 2)))
	}
	src := app.NewNibiruApp(log.NewNopLogger(), sourceDB, nil, false, retirementOptions(sourceHome))
	retire := upgrades.Upgrade3_0_0
	var legacy []storetypes.StoreKey
	for _, name := range retire.StoreUpgrades.Deleted {
		key := storetypes.NewKVStoreKey(name)
		if name != "feeibc" {
			legacy = append(legacy, key)
		}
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

	for _, key := range legacy {
		ctx.KVStore(key).Set([]byte("legacy"), []byte(key.Name()))
	}

	k := src.UpgradeKeeper
	address, ok := k.ContractAddr(ctx)
	require.True(t, ok)
	original := src.WasmKeeper.GetContractInfo(ctx, address)
	require.NotNil(t, original)
	require.Equal(t, upgrade.ContractWasmSHA256, hex.EncodeToString(src.WasmKeeper.GetCodeInfo(ctx, original.CodeID).CodeHash))
	versions := k.GetModuleVersionMap(ctx)
	versions["authz"], versions["devgas"], versions["feeibc"], versions["feegrant"] = 2, 1, 1, 2
	versions["unrelated-history"] = 17
	k.SetModuleVersionMap(ctx, versions)
	// The Treasury authorizes self-migration before scheduling the node upgrade.
	before := queryUpgradeSnapshot(t, src, ctx)
	root, err := src.SudoKeeper.GetRootAddr(ctx)
	require.NoError(t, err)
	wasm := wasmkeeper.NewDefaultPermissionKeeper(src.WasmKeeper)
	access := wasmtypes.AccessTypeAnyOfAddresses.With(address)
	artifact, err := os.ReadFile("testdata/x_upgrade_v2_27.wasm.gz")
	require.NoError(t, err)
	id, _, err := wasm.Create(ctx, root, artifact, &access)
	require.NoError(t, err)
	msg := []byte(fmt.Sprintf(`{"migrate":{"code_id":%d,"msg":"e30="}}`, id))
	_, err = wasm.Execute(ctx, address, root, msg, sdk.NewCoins())
	require.NoError(t, err)
	require.Equal(t, before, queryUpgradeSnapshot(t, src, ctx))
	next := src.WasmKeeper.PeekAutoIncrementID(ctx, wasmtypes.KeySequenceCodeID)
	require.NoError(t, src.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	src.EndBlock(sdk.RequestEndBlock{Height: header.Height})
	src.Commit()
	require.NoError(t, src.UpgradeKeeper.DumpUpgradeInfoToDisk(plan.Height, plan))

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
	wire, err := snapshot.ToABCI()
	require.NoError(t, err)
	offer := dst.OfferSnapshot(abci.RequestOfferSnapshot{Snapshot: &wire, AppHash: commit.Hash})
	require.Equal(t, abci.ResponseOfferSnapshot_ACCEPT, offer.Result)
	onHeader := flatshadow.SnapshotHeader(dst.CommitMultiStore())
	require.NotNil(t, onHeader)
	onHeader(commit.Version, commit.Hash, header.Time)
	for i := uint32(0); i < snapshot.Chunks; i++ {
		chunk, err := src.SnapshotManager().LoadChunk(snapshot.Height, snapshot.Format, i)
		require.NoError(t, err)
		response := dst.ApplySnapshotChunk(abci.RequestApplySnapshotChunk{Index: i, Chunk: chunk})
		require.Equal(t, abci.ResponseApplySnapshotChunk_ACCEPT, response.Result)
	}

	expected := queryUpgradeSnapshot(t, src, src.NewUncachedContext(true, header))
	check := func(a *app.NibiruApp) {
		t.Helper()
		require.Equal(t, commit, a.LastCommitID())
		for _, key := range a.GetStoreKeys() {
			require.NotContains(t, retire.StoreUpgrades.Deleted, key.Name())
		}
		ctx, err := a.CreateQueryContext(0, false)
		require.NoError(t, err)
		require.Equal(t, header.Time, ctx.BlockTime())
		versions := a.UpgradeKeeper.GetModuleVersionMap(ctx)
		for _, name := range retire.StoreUpgrades.Deleted {
			require.NotContains(t, versions, name)
		}
		require.Equal(t, uint64(17), versions["unrelated-history"])
		addr, active := a.UpgradeKeeper.ContractAddr(ctx)
		require.True(t, active)
		require.Equal(t, address, addr)
		info := a.WasmKeeper.GetContractInfo(ctx, addr)
		require.NotNil(t, info)
		require.Equal(t, id, info.CodeID)
		require.Equal(t, next, a.WasmKeeper.PeekAutoIncrementID(ctx, wasmtypes.KeySequenceCodeID))
		require.Equal(t, original.Admin, info.Admin)
		code := a.WasmKeeper.GetCodeInfo(ctx, info.CodeID)
		require.NotNil(t, code)
		require.Equal(t, upgrade.ContractWasmV3SHA256, hex.EncodeToString(code.CodeHash))
		require.Equal(t, access, code.InstantiateConfig)
		_, pending := a.UpgradeKeeper.GetUpgradePlan(ctx)
		require.False(t, pending)
		require.Equal(t, plan.Height, a.UpgradeKeeper.GetDoneHeight(ctx, plan.Name))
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
	check(src)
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
	historical, err := restarted.CreateQueryContext(commit.Version, false)
	require.NoError(t, err)
	require.Equal(t, expected, queryUpgradeSnapshot(t, restarted, historical))
	return src, restarted, header
}

func TestRetirementRejectsBootstrapContract(t *testing.T) {
	a, ctx := testapp.NewNibiruTestAppAndContext()
	k := a.UpgradeKeeper
	versions := k.GetModuleVersionMap(ctx)
	versions["authz"] = 2
	k.SetModuleVersionMap(ctx, versions)
	plan := upgrades.Upgrade3_0_0
	h := plan.Handler.Handler(a.ModuleManager, a.Configurator(), &a.PublicKeepers)
	_, err := h(ctx, upgradetypes.Plan{Name: plan.UpgradeName}, versions)
	require.ErrorContains(t, err, upgrade.ContractWasmV3SHA256)
	require.Equal(t, versions, k.GetModuleVersionMap(ctx))
}
