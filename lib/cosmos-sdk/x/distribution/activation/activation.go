// Package activation moves the distribution module's state into the
// x-distribution contract. It is separate from the keeper because the tests of
// x/wasm/keeper import the keeper.
package activation

import (
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// Contract describes the x-distribution contract for xcontract.ActivateAll.
// Staking, slashing and distribution must switch in the same block. Call
// [Grant] after the contract is registered.
func Contract(wasm *wasmkeeper.Keeper, store storetypes.StoreKey, bondDenom string, code []byte) xcontract.Contract[xcontract.None] {
	return xcontract.Contract[xcontract.None]{
		Wasm: wasm, Role: keeper.ContractRole, Label: "x-distribution",
		Creator: authtypes.NewModuleAddress("x-distribution-adapter"), Code: code,
		Store: store,
		LegacyPrefixes: [][]byte{
			types.FeePoolKey, types.ProposerKey, types.ValidatorOutstandingRewardsPrefix,
			types.DelegatorWithdrawAddrPrefix, types.DelegatorStartingInfoPrefix,
			types.ValidatorHistoricalRewardsPrefix, types.ValidatorCurrentRewardsPrefix,
			types.ValidatorAccumulatedCommissionPrefix, types.ValidatorSlashEventPrefix, types.ParamsKey,
		},
		Records: func(ctx sdk.Context, emit xcontract.Emit) error {
			_, err := mapping.MapDistribution(ctx.KVStore(store), bondDenom, mapping.Sink(emit))
			return err
		},
	}
}

// Grant lets the contract pay from the distribution account, and take coins
// for the community pool from an account that calls it directly.
func Grant(ctx sdk.Context, wasm *wasmkeeper.Keeper) error {
	return wasm.SetXGrant(ctx, keeper.ContractRole, wasmkeeper.XGrant{
		Module: types.ModuleName, SendFromModule: true, SendFromCaller: true,
	})
}
