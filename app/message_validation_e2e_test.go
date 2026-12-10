//go:build nibiru_upgrade_e2e_abci2

package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

func TestABCI2UpgradeActivatesMessageValidation(t *testing.T) {
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	plan := upgradetypes.Plan{Name: "e2e-abci-v2", Height: ctx.BlockHeight()}
	next := ctx.WithBlockHeight(plan.Height + 1)
	require.False(t, nibiru.UpgradeKeeper.MessageValidationActive(next))
	require.False(t, nibiru.EvmKeeper.PrecompileABILimitActive(next))

	msg := &upgradetypes.MsgSoftwareUpgrade{
		Authority: authtypes.NewModuleAddress(govtypes.ModuleName).String(),
		Plan:      plan,
	}
	handler := nibiru.MsgServiceRouter().Handler(msg)
	require.NotNil(t, handler)
	_, err := handler(ctx, msg)
	require.NoError(t, err)

	nibiru.BeginBlocker(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
	require.Equal(t, plan.Height, nibiru.UpgradeKeeper.GetDoneHeight(ctx, plan.Name))
	require.False(t, nibiru.UpgradeKeeper.MessageValidationActive(ctx))
	require.True(t, nibiru.UpgradeKeeper.MessageValidationActive(next))
	require.True(t, nibiru.EvmKeeper.PrecompileABILimitActive(next))
}
