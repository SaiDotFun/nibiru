package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
)

func TestExportWithStakingContract(t *testing.T) {
	chain, ctx, addr, _ := moduleReader(t)
	require.NoError(t, chain.WasmKeeper.RegisterXContract(ctx, stakingkeeper.ContractRole, addr))
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()

	_, err := chain.ExportAppStateAndValidators(true, nil, nil)
	require.ErrorContains(t, err, "cannot export at zero height with the staking contract active")
	exported, err := chain.ExportAppStateAndValidators(false, nil, nil)
	require.NoError(t, err)
	require.Equal(t, chain.LastBlockHeight()+1, exported.Height)
}
