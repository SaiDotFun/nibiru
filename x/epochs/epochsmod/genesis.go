package epochsmod

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/epochs/keeper"
)

// InitGenesis sets epoch info from genesis
func InitGenesis(ctx sdk.Context, k keeper.Keeper, genState epochs.GenesisState) (err error) {
	err = genState.Validate()
	if err != nil {
		return
	}
	for _, epoch := range genState.Epochs {
		if err = k.AddEpochInfo(ctx, epoch); err != nil {
			return err
		}
	}
	return
}

// ExportGenesis returns the module's exported genesis. Once x-epochs is
// active its schedules travel in the Wasm genesis instead.
func ExportGenesis(ctx sdk.Context, k keeper.Keeper) *epochs.GenesisState {
	if _, active := k.ContractAddr(ctx); active {
		return &epochs.GenesisState{}
	}
	return &epochs.GenesisState{
		Epochs: k.AllEpochInfos(ctx),
	}
}
