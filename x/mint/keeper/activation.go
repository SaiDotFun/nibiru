package keeper

import (
	"fmt"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/collections"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

// contract describes the embedded x-mint policy. The contract takes over the
// period, skipped epochs and parameters, stored at namespaces 0, 1 and 2.
func (k Keeper) contract() xcontract.Contract[contractState] {
	var legacy [][]byte
	for _, namespace := range []collections.Namespace{0, 1, 2} {
		legacy = append(legacy, append(namespace.Prefix(), sdk.Uint64ToBigEndian(0)...))
	}
	return xcontract.Contract[contractState]{
		Wasm:    k.wasm,
		Role:    contractRole,
		Label:   "x-mint",
		Creator: ContractSender(),
		Code:    mint.ContractWasm(),
		Fields: []xcontract.Field{
			{Key: "adapter", Value: ContractSender().String()},
			{Key: "inflation_account", Value: k.moduleAddr.String()},
		},
		Store:      k.storeKey,
		LegacyKeys: legacy,
		Snapshot: func(ctx sdk.Context) (contractState, error) {
			params, err := k.Params.Get(ctx)
			if err != nil {
				return contractState{}, fmt.Errorf("read legacy mint parameters: %w", err)
			}
			return ContractSnapshot(mint.GenesisState{
				Params:        params,
				Period:        k.CurrentPeriod.Peek(ctx),
				SkippedEpochs: k.NumSkippedEpochs.Peek(ctx),
			}), nil
		},
	}
}

// ActivateContract installs the embedded policy during the enabling upgrade.
func (k Keeper) ActivateContract(ctx sdk.Context) error {
	return k.contract().Activate(ctx)
}

// InitContract restores the mint binding after Wasm genesis, or installs the
// policy when creating is enabled and the contract does not exist yet.
func (k Keeper) InitContract(ctx sdk.Context, create bool) error {
	return k.contract().Init(ctx, create)
}
