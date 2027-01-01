package app_test

import (
	"slices"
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
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// Exercise the IAVL retirement and snapshot controls without selecting a public chain.
func useIAVLRetirement(t *testing.T) {
	t.Helper()
	saved := app.Upgrades
	t.Cleanup(func() { app.Upgrades = saved })
	app.Upgrades = slices.Clone(saved)
	for i, u := range app.Upgrades {
		if u.UpgradeName == upgrades.Upgrade3_0_0.UpgradeName {
			app.Upgrades[i].FlatStore = nil
		}
	}
}

func retirementOptions(home string) sims.AppOptionsMap {
	return sims.AppOptionsMap{flags.FlagHome: home, flags.FlagChainID: "retirement-test"}
}

func TestInertStoreRetirement(t *testing.T) {
	useIAVLRetirement(t)
	db := tmdb.NewMemDB()
	opts := retirementOptions(t.TempDir())
	open := func(load bool) *app.NibiruApp { return app.NewNibiruApp(log.NewNopLogger(), db, nil, load, opts) }
	plan := upgrades.Upgrade3_0_0
	names := plan.StoreUpgrades.Deleted
	require.ElementsMatch(t, []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "icacontroller", "icahost", "transfer", "crisis", "oracle"}, names)
	// Copying this plan's keys into an unrelated upgrade must not authorize detachment.
	other := upgrades.NewVanillaUpgrade("unrelated")
	other.StoreUpgrades.Deleted = names
	alias := plan
	alias.UpgradeName = "other-version"
	app.Upgrades = append([]upgrades.Upgrade{other, alias}, app.Upgrades...)

	before := open(false)
	ms := before.CommitMultiStore().(*rootmulti.Store)
	for _, name := range (upgrades.Handler_v3_0{}).RetiredModuleNames() {
		require.NotContains(t, before.ModuleManager.Modules, name)
	}
	for _, name := range names {
		require.Nil(t, before.GetKey(name))
		ms.MountStoreWithDB(storetypes.NewKVStoreKey(name), storetypes.StoreTypeIAVL, nil)
	}
	require.NoError(t, before.LoadLatestVersion())
	key := []byte{1}
	for _, name := range []string{"authz", "devgas", "feegrant", "bank"} {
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
	write(alias.UpgradeName, 2)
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
	for _, name := range names {
		require.Nil(t, current.GetStoreByName(name))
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
	for _, name := range []string{"feeibc", "transfer", "interchainaccounts", "oracle"} {
		require.True(t, restarted.BankKeeper.BlockedAddr(authtypes.NewModuleAddress(name)), name)
	}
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
	useIAVLRetirement(t)
	retirement := upgrades.Handler_v3_0{}
	plan := upgrades.Upgrade3_0_0
	for _, tc := range []struct {
		name        string
		stores      []string
		populateFee bool
		want        string
	}{
		{"all stores absent", nil, false, "incomplete store retirement layout"},
		{"missing ICA host store", slices.DeleteFunc(retirement.RetiredStoreNames(), func(s string) bool { return s == "icahost" }), false, "incomplete store retirement layout"},
		{"extra store", append(retirement.RetiredStoreNames(), "forgotten"), false, "cannot drop forgotten without a scheduled store deletion at height 2"},
		{"unexpected fee state", retirement.RetiredStoreNames(), true, "feeibc must be empty before retirement"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := tmdb.NewMemDB()
			opts := retirementOptions(t.TempDir())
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
			require.PanicsWithValue(t, tc.want, func() { open() })
			info, err := ms.GetCommitInfo(1)
			require.NoError(t, err)
			require.Equal(t, first, info.CommitID())
		})
	}
}

func TestRetiredDevgasProposalRemainsReadable(t *testing.T) {
	a, ctx := testapp.NewNibiruTestAppAndContext()
	msgs := []sdk.Msg{&devgastypes.MsgUpdateParams{}, &devgastypes.MsgRegisterFeeShare{},
		&devgastypes.MsgUpdateFeeShare{}, &devgastypes.MsgCancelFeeShare{}}
	proposal, err := govv1.NewProposal(msgs, 42, ctx.BlockTime(), ctx.BlockTime(), "", "legacy", "legacy fee changes", authtypes.NewModuleAddress("proposer"))
	require.NoError(t, err)
	a.GovKeeper.SetProposal(ctx, proposal)
	stored, found, err := a.GovKeeper.GetProposalE(ctx, proposal.Id)
	require.NoError(t, err)
	require.True(t, found)
	got, err := stored.GetMsgs()
	require.NoError(t, err)
	require.Len(t, got, len(msgs))
	for i, msg := range got {
		require.IsType(t, msgs[i], msg)
		require.Nil(t, a.MsgServiceRouter().Handler(msg))
	}
}
