package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestActivateStakingFamily runs the upgrade's activation on a test app, then
// a few blocks with all four contracts registered.
func TestActivateStakingFamily(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	require.NoError(t, nibiru.ActivateStakingFamily(ctx))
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
