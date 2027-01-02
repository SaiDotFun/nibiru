package app_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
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

func TestZeroHeightExportChecksSupply(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	chain.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	chain.Commit()

	// Give one denom a supply with no matching account balance.
	state := chain.NewContext(true, ctx.BlockHeader())
	coin := sdk.NewInt64Coin("unbacked", 1)
	amount, err := coin.Amount.Marshal()
	require.NoError(t, err)
	state.KVStore(chain.UnsafeFindStoreKey(banktypes.StoreKey)).Set(append(banktypes.SupplyKey, coin.Denom...), amount)

	defer func() {
		require.Contains(t, fmt.Sprint(recover()), "bank/total-supply")
	}()
	_, _ = chain.ExportAppStateAndValidators(true, nil, nil)
}
