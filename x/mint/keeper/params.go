package keeper

import (
	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/mint"
)

func (k Keeper) GetParams(ctx sdk.Context) mint.Params {
	params, err := k.readParams(ctx)
	if err != nil {
		panic(err)
	}
	return params
}

func (k Keeper) readParams(ctx sdk.Context) (mint.Params, error) {
	if _, active := k.ContractAddr(ctx); active {
		state, err := k.ContractState(ctx)
		return state.Params, err
	}
	params, _ := k.Params.Get(ctx)
	return params, nil
}

func (k Keeper) GetPolynomialFactors(ctx sdk.Context) (res []sdkmath.LegacyDec) {
	return k.GetParams(ctx).PolynomialFactors
}

func (k Keeper) GetInflationDistribution(ctx sdk.Context) (res mint.InflationDistribution) {
	return k.GetParams(ctx).InflationDistribution
}

func (k Keeper) GetInflationEnabled(ctx sdk.Context) (res bool) {
	return k.GetParams(ctx).InflationEnabled
}

func (k Keeper) GetEpochsPerPeriod(ctx sdk.Context) (res uint64) {
	return k.GetParams(ctx).EpochsPerPeriod
}

func (k Keeper) GetPeriodsPerYear(ctx sdk.Context) (res uint64) {
	return k.GetParams(ctx).PeriodsPerYear
}
