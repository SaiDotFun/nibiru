package keeper

import (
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
