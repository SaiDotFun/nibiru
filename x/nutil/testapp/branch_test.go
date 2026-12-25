package testapp

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestBranchState(t *testing.T) {
	nibiru, ctx := NewNibiruTestAppAndContext()
	ctx = ctx.WithChainID("nibiru-testnet-2")
	addr := sdk.AccAddress("branch_state_address")
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 7))
	gasBefore, eventsBefore := ctx.GasMeter().GasConsumed(), len(ctx.EventManager().Events())

	branch := BranchState(ctx)
	require.Equal(t, ctx.ChainID(), branch.ChainID())
	require.Equal(t, ctx.BlockHeader(), branch.BlockHeader())
	require.NoError(t, FundAccount(nibiru.BankKeeper, branch, addr, coins))
	require.Equal(t, coins, nibiru.BankKeeper.GetAllBalances(branch, addr))
	require.NotEmpty(t, branch.EventManager().Events())

	require.Equal(t, gasBefore, ctx.GasMeter().GasConsumed())
	require.Len(t, ctx.EventManager().Events(), eventsBefore)
	require.True(t, nibiru.BankKeeper.GetAllBalances(ctx, addr).IsZero())
	require.True(t, nibiru.BankKeeper.GetAllBalances(BranchState(ctx), addr).IsZero())
}
