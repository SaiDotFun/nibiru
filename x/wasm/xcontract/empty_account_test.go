package xcontract_test

import (
	"crypto/sha256"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

func predicted[S xcontract.State](c xcontract.Contract[S]) sdk.AccAddress {
	hash := sha256.Sum256(c.Code)
	return wasmkeeper.BuildContractAddressPredictable(hash[:], c.Creator, []byte(c.Label), nil)
}

// fundPredicted sends coins to the address mint's contract will take, which
// creates a base account there, and returns the address and its balance.
func fundPredicted(t *testing.T, chain *app.NibiruApp, ctx sdk.Context) (sdk.AccAddress, sdk.Coins) {
	addr := predicted(chain.InflationKeeper.Contract())
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 1_234_567))
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, coins))
	require.NotNil(t, chain.AccountKeeper.GetAccount(ctx, addr))
	return addr, coins
}

func TestActivateOverEmptyAccount(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	addr, coins := fundPredicted(t, chain, ctx)
	before := chain.AccountKeeper.GetAccount(ctx, addr)

	require.NoError(t, chain.InflationKeeper.ActivateContract(ctx))
	require.Equal(t, before, chain.AccountKeeper.GetAccount(ctx, addr))
	got, active := chain.InflationKeeper.Contract().Addr(ctx)
	require.True(t, active)
	require.Equal(t, addr, got)
	require.Equal(t, coins, chain.BankKeeper.GetAllBalances(ctx, addr))
	require.NotNil(t, chain.WasmKeeper.GetContractInfo(ctx, addr))
}

func TestActivateRefusesUsedAccount(t *testing.T) {
	for name, claim := range map[string]func(*app.NibiruApp, sdk.Context, sdk.AccAddress){
		"public key": func(chain *app.NibiruApp, ctx sdk.Context, addr sdk.AccAddress) {
			acc := chain.AccountKeeper.GetAccount(ctx, addr)
			require.NoError(t, acc.SetPubKey(secp256k1.GenPrivKey().PubKey()))
			chain.AccountKeeper.SetAccount(ctx, acc)
		},
		"sequence": func(chain *app.NibiruApp, ctx sdk.Context, addr sdk.AccAddress) {
			acc := chain.AccountKeeper.GetAccount(ctx, addr)
			require.NoError(t, acc.SetSequence(1))
			chain.AccountKeeper.SetAccount(ctx, acc)
		},
		"code": func(chain *app.NibiruApp, ctx sdk.Context, addr sdk.AccAddress) {
			acc, ok := chain.AccountKeeper.GetAccount(ctx, addr).(eth.EthAccountI)
			require.True(t, ok)
			require.NoError(t, acc.SetCodeHash(gethcommon.HexToHash("0x0101")))
			chain.AccountKeeper.SetAccount(ctx, acc)
		},
	} {
		t.Run(name, func(t *testing.T) {
			chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
			addr, coins := fundPredicted(t, chain, ctx)
			claim(chain, ctx, addr)
			require.Error(t, chain.InflationKeeper.ActivateContract(ctx))
			_, active := chain.InflationKeeper.Contract().Addr(ctx)
			require.False(t, active)
			require.Nil(t, chain.WasmKeeper.GetContractInfo(ctx, addr))
			require.Equal(t, coins, chain.BankKeeper.GetAllBalances(ctx, addr))
		})
	}
}
