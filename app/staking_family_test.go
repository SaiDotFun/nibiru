package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/app"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestActivateStakingFamily runs the upgrade's activation on a test app, then
// a few blocks with all four contracts registered.
func TestActivateStakingFamily(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	sk := nibiru.M4SlashingKeeper()
	before, err := sk.Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.NoError(t, nibiru.ActivateStakingFamily(ctx))
	// The native params record is gone; the query now reads the contract.
	require.Empty(t, ctx.KVStore(nibiru.UnsafeFindStoreKey("slashing")).Get(slashingtypes.ParamsKey))
	after, err := sk.Params(ctx, &slashingtypes.QueryParamsRequest{})
	require.NoError(t, err)
	require.Equal(t, before.Params, after.Params)
	for _, role := range []string{"x/staking", "x/slashing", "x/distribution", "x/gov"} {
		_, ok := nibiru.WasmKeeper.XContract(ctx, role)
		require.True(t, ok, role)
	}
	vals := nibiru.StakingKeeper.GetBondedValidatorsByPower(ctx)
	require.NotEmpty(t, vals)
	for h := ctx.BlockHeight() + 1; h < ctx.BlockHeight()+4; h++ {
		bctx := ctx.WithBlockHeight(h)
		nibiru.BeginBlocker(bctx, sdk.RequestBeginBlock{})
		nibiru.EndBlocker(bctx, sdk.RequestEndBlock{Height: h})
	}
	require.Len(t, nibiru.StakingKeeper.GetBondedValidatorsByPower(ctx), len(vals))
}

// TestStakingFamilyRefusesPartialSwitch: x/staking without x/slashing panics
// at the first jail, so the handler must fail cleanly and write nothing.
func TestStakingFamilyRefusesPartialSwitch(t *testing.T) {
	for _, role := range []string{"x/staking", "x/slashing", "x/distribution"} {
		nibiru, ctx := testapp.NewNibiruTestAppAndContext()
		err := nibiru.M4ActivateStakingFamilyWithout(ctx, role)
		require.ErrorContains(t, err, "without "+role)
		for _, r := range []string{"x/staking", "x/slashing", "x/distribution", "x/gov"} {
			_, ok := nibiru.WasmKeeper.XContract(ctx, r)
			require.False(t, ok, r)
		}
	}
}

// TestAllEightUpgrade runs the x-all-eight plan: every system role of the
// leaf and staking-family upgrades is registered afterwards.
func TestAllEightUpgrade(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	plan := upgradetypes.Plan{Name: app.UpgradeAllEight, Height: ctx.BlockHeight()}
	require.NoError(t, nibiru.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	nibiru.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
	for _, role := range []string{"x/sudo", "x/epochs", "x/mint", "x/tokenfactory",
		"x/staking", "x/slashing", "x/distribution", "x/gov"} {
		_, ok := nibiru.WasmKeeper.XContract(ctx, role)
		require.True(t, ok, role)
	}
}
