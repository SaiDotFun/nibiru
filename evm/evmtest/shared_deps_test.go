package evmtest_test

import (
	"math/big"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// Creating an app replaces the precompiles of the whole process, and a test
// must not see the state another one wrote.
func TestSharedTestDeps(t *testing.T) {
	first := evmtest.SharedTestDeps()
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 7))
	require.NoError(t, testapp.FundAccount(first.App.BankKeeper, first.Ctx(), first.Sender.NibiruAddr, coins))
	first.GenState.FuntokenMappings = []evm.FunToken{{}}

	evmtest.NewTestDeps()

	second := evmtest.SharedTestDeps()
	require.Same(t, first.App, second.App)
	require.Empty(t, second.GenState.FuntokenMappings)
	require.NotEqual(t, first.Sender.EthAddr, second.Sender.EthAddr)
	require.True(t, second.App.BankKeeper.GetAllBalances(second.Ctx(), first.Sender.NibiruAddr).IsZero())

	require.NoError(t, testapp.FundAccount(second.App.BankKeeper, second.Ctx(), second.Sender.NibiruAddr, coins))
	abi := embeds.SmartContract_FunToken.ABI
	input, err := abi.Pack("bankBalance", second.Sender.EthAddr, "unibi")
	require.NoError(t, err)
	evmObj, _ := second.NewEVM()
	resp, err := second.EvmKeeper.CallContract(evmObj, second.Sender.EthAddr,
		&precompile.PrecompileAddr_FunToken, input, 5_000_000, evm.COMMIT_READONLY, nil)
	require.NoError(t, err)
	values, err := abi.Unpack("bankBalance", resp.Ret)
	require.NoError(t, err)
	require.Equal(t, big.NewInt(7), values[0])
}
