package keeper_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

func TestActivationSnapshotMismatchLeavesNoState(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	k := chain.InflationKeeper
	want := k.GetParams(ctx)
	c := k.LossyContract()

	require.ErrorContains(t, c.Activate(ctx), "x-mint contract state differs from legacy state")
	_, active := k.ContractAddr(ctx)
	require.False(t, active)
	n := 0
	chain.WasmKeeper.IterateContractsByCreator(ctx, c.Creator, func(sdk.AccAddress) bool { n++; return false })
	require.Zero(t, n)
	params, err := k.Params.Get(ctx)
	require.NoError(t, err, "legacy params stay")
	require.Equal(t, want, params)
}
