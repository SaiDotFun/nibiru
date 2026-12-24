package app_test

import (
	"testing"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// Exercise application startup with synthetic legacy trees. This deliberately
// stops below ABCI. No production upgrade declares this layout change.
func TestInertStoreRetirement(t *testing.T) {
	db := tmdb.NewMemDB()
	opts := sims.AppOptionsMap{flags.FlagHome: t.TempDir()}
	open := func(load bool) *app.NibiruApp { return app.NewNibiruApp(log.NewNopLogger(), db, nil, load, opts) }
	plan := upgrades.InertStoreRetirement{}.Upgrade("test-retire")
	names := plan.StoreUpgrades.Deleted
	require.ElementsMatch(t, []string{"authz", "devgas", "feeibc", "feegrant", "crisis", "oracle"}, names)
	previous := app.Upgrades
	defer func() { app.Upgrades = previous }()
	// Copying this plan's keys into an unrelated upgrade must not authorize detachment.
	other := upgrades.NewVanillaUpgrade("unrelated")
	other.StoreUpgrades.Deleted = names
	app.Upgrades = []upgrades.Upgrade{plan, other}

	before := open(false)
	ms := before.CommitMultiStore().(*rootmulti.Store)
	for _, name := range names {
		require.Nil(t, before.GetKey(name))
		require.NotContains(t, before.ModuleManager.Modules, name)
		ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, before.LoadLatestVersion())
	key := []byte{1}
	for _, name := range []string{"authz", "devgas", "feegrant", "crisis", "oracle", "bank"} {
		ms.GetStoreByName(name).(storetypes.KVStore).Set(key, []byte("fixture"))
	}
	first := ms.Commit()
	require.Equal(t, int64(1), first.Version)
	require.Panics(t, func() { open(true) })
	write := func(name string, height int64) {
		require.NoError(t, before.UpgradeKeeper.DumpUpgradeInfoToDisk(height, upgradetypes.Plan{Name: name}))
	}
	write(other.UpgradeName, 2)
	require.Panics(t, func() { open(true) })
	write(plan.UpgradeName, 3)
	require.Panics(t, func() { open(true) })
	write(plan.UpgradeName, 2)
	stale := open(false)
	require.ErrorContains(t, stale.LoadLatestVersion(), "requires committed upgrade")
	ctx := before.NewUncachedContext(false, cmtproto.Header{Height: 1})
	require.NoError(t, before.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{Name: plan.UpgradeName, Height: 3}))
	scheduled := ms.Commit()
	write(plan.UpgradeName, 3)
	transition := open(true)
	current := transition.CommitMultiStore().(*rootmulti.Store)
	require.Equal(t, scheduled, current.LastCommitID())
	// feeibc is mounted to check it is empty; the next commit removes it.
	for _, name := range names {
		require.Nil(t, transition.GetKey(name))
	}
	expected := current.WorkingHash()
	second := current.Commit()
	require.Equal(t, expected, second.Hash)
	restarted := open(true)
	after := restarted.CommitMultiStore().(*rootmulti.Store)
	require.Equal(t, second, after.LastCommitID())
	for _, name := range names {
		require.Nil(t, current.GetStoreByName(name))
		require.Nil(t, after.GetStoreByName(name))
	}
	require.True(t, restarted.BankKeeper.BlockedAddr(authtypes.NewModuleAddress("feeibc")))
	require.Equal(t, []byte("fixture"), after.GetStoreByName("bank").(storetypes.KVStore).Get(key))
	require.Equal(t, current.WorkingHash(), after.Commit().Hash)
}

func TestDisabledAuthzRoutesWithoutStore(t *testing.T) {
	a, ctx := testapp.NewNibiruTestAppAndContext()
	require.Nil(t, a.GetKey("authz"))
	from, to := authtypes.NewModuleAddress("from"), authtypes.NewModuleAddress("to")
	const send = "/cosmos.bank.v1beta1.MsgSend"
	grant, err := authz.NewMsgGrant(from, to, authz.NewGenericAuthorization(send), nil)
	require.NoError(t, err)
	revoke := authz.NewMsgRevoke(from, to, send)
	exec := authz.NewMsgExec(to, []sdk.Msg{&revoke})
	for _, msg := range []sdk.Msg{grant, &exec, &revoke} {
		handler := a.MsgServiceRouter().Handler(msg)
		require.NotNil(t, handler)
		_, err := handler(ctx, msg)
		require.ErrorIs(t, err, authz.ErrAuthzDisabled)
	}
	for _, method := range []string{"Grants", "GranterGrants", "GranteeGrants"} {
		require.NotNil(t, a.GRPCQueryRouter().Route("/cosmos.authz.v1beta1.Query/"+method))
	}
}

func TestStoreRetirementRejectsUnexpectedLayout(t *testing.T) {
	retirement := upgrades.InertStoreRetirement{}
	plan := retirement.Upgrade("test-retire")
	previous := app.Upgrades
	defer func() { app.Upgrades = previous }()
	app.Upgrades = []upgrades.Upgrade{plan}
	for _, tc := range []struct {
		name        string
		stores      []string
		populateFee bool
		want        string
	}{
		{"all stores absent", nil, false, "incomplete store retirement layout"},
		{"missing store", []string{"authz", "feeibc"}, false, "incomplete store retirement layout"},
		{"extra store", append(retirement.RetiredStoreNames(), "forgotten"), false, "cannot drop forgotten without a scheduled store deletion at height 2"},
		// Found by reading the store, when the node loads it.
		{"unexpected fee state", retirement.RetiredStoreNames(), true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := tmdb.NewMemDB()
			opts := sims.NewAppOptionsWithFlagHome(t.TempDir())
			open := func() *app.NibiruApp { return app.NewNibiruApp(log.NewNopLogger(), db, nil, false, opts) }
			before := open()
			ms := before.CommitMultiStore().(*rootmulti.Store)
			for _, name := range tc.stores {
				ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
			}
			require.NoError(t, before.LoadLatestVersion())
			if tc.populateFee {
				ms.GetStoreByName("feeibc").(storetypes.KVStore).Set([]byte("key"), []byte("unexpected"))
			}
			first := ms.Commit()
			require.NoError(t, before.UpgradeKeeper.DumpUpgradeInfoToDisk(2, upgradetypes.Plan{Name: plan.UpgradeName}))
			if tc.want == "" {
				require.ErrorContains(t, open().LoadLatestVersion(), "feeibc must be empty before retirement")
			} else {
				require.PanicsWithValue(t, tc.want, func() { open() })
			}
			info, err := ms.GetCommitInfo(1)
			require.NoError(t, err)
			require.Equal(t, first, info.CommitID())
		})
	}
}

// The IBC retirement also deletes feeibc. If it ran first, this retirement
// must still detach the other retired stores.
func TestInertStoreRetirementAfterFeeIBCRetired(t *testing.T) {
	plan := upgrades.InertStoreRetirement{}.Upgrade("test-retire")
	previous := app.Upgrades
	defer func() { app.Upgrades = previous }()
	app.Upgrades = []upgrades.Upgrade{plan}

	db := tmdb.NewMemDB()
	opts := sims.NewAppOptionsWithFlagHome(t.TempDir())
	open := func(load bool) *app.NibiruApp { return app.NewNibiruApp(log.NewNopLogger(), db, nil, load, opts) }
	before := open(false)
	ms := before.CommitMultiStore().(*rootmulti.Store)
	for _, name := range plan.StoreUpgrades.Deleted {
		if name != "feeibc" {
			ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
		}
	}
	require.NoError(t, before.LoadLatestVersion())
	ms.GetStoreByName("authz").(storetypes.KVStore).Set([]byte{1}, []byte("grant"))
	ctx := before.NewUncachedContext(false, cmtproto.Header{Height: 1})
	require.NoError(t, before.UpgradeKeeper.ScheduleUpgrade(ctx, upgradetypes.Plan{Name: plan.UpgradeName, Height: 2}))
	ms.Commit()
	require.NoError(t, before.UpgradeKeeper.DumpUpgradeInfoToDisk(2, upgradetypes.Plan{Name: plan.UpgradeName}))

	after := open(true)
	current := after.CommitMultiStore().(*rootmulti.Store)
	for _, name := range plan.StoreUpgrades.Deleted {
		require.Nil(t, current.GetStoreByName(name))
	}
	commit := current.Commit()
	info, err := current.GetCommitInfo(commit.Version)
	require.NoError(t, err)
	for _, s := range info.StoreInfos {
		require.NotContains(t, plan.StoreUpgrades.Deleted, s.Name)
	}
}

// The IBC retirement deletes other stores plus feeibc. In a binary that
// holds both upgrades, either one may run on state the other already
// changed. "legacyx" stands in for the IBC stores.
func TestStoreRetirementWithAnotherDeletingUpgrade(t *testing.T) {
	inert := upgrades.InertStoreRetirement{}.Upgrade("test-retire")
	other := upgrades.NewVanillaUpgrade("test-other")
	other.StoreUpgrades.Deleted = []string{"legacyx", "feeibc"}
	for _, tc := range []struct {
		name    string
		run     upgrades.Upgrade
		present []string
	}{
		{"inert after the other", inert, []string{"authz", "devgas", "feegrant", "crisis", "oracle"}},
		{"other after the inert", other, []string{"legacyx"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			previous := app.Upgrades
			defer func() { app.Upgrades = previous }()
			app.Upgrades = []upgrades.Upgrade{inert, other}

			db := tmdb.NewMemDB()
			opts := sims.NewAppOptionsWithFlagHome(t.TempDir())
			open := func(load bool) *app.NibiruApp { return app.NewNibiruApp(log.NewNopLogger(), db, nil, load, opts) }
			before := open(false)
			ms := before.CommitMultiStore().(*rootmulti.Store)
			for _, name := range tc.present {
				ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
			}
			require.NoError(t, before.LoadLatestVersion())
			ctx := before.NewUncachedContext(false, cmtproto.Header{Height: 1})
			plan := upgradetypes.Plan{Name: tc.run.UpgradeName, Height: 2}
			require.NoError(t, before.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
			ms.Commit()

			// Without the scheduled upgrade the node refuses to start.
			require.Panics(t, func() { open(true) })
			require.NoError(t, before.UpgradeKeeper.DumpUpgradeInfoToDisk(2, plan))
			after := open(true)
			current := after.CommitMultiStore().(*rootmulti.Store)
			commit := current.Commit()
			info, err := current.GetCommitInfo(commit.Version)
			require.NoError(t, err)
			for _, s := range info.StoreInfos {
				require.NotContains(t, tc.present, s.Name)
			}
			// A restart after the upgrade loads the same commit.
			require.Equal(t, commit, open(true).CommitMultiStore().LastCommitID())
		})
	}
}
