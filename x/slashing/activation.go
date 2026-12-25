package slashing

import (
	"encoding/hex"
	"encoding/json"
	"fmt"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// BindWasm makes the native keepers, and every copy of them, use the contract
// from the block where an upgrade registers it. Pass the result's StakingHooks
// to the staking keeper's BindContract, after distribution's hook.
func BindWasm(wasm *wasmkeeper.Keeper, slashing slashingkeeper.Keeper, evidence evidencekeeper.Keeper) Contract {
	contract := NewContract(wasm, wasmkeeper.NewDefaultPermissionKeeper(wasm))
	slashing.RouteToContract(server{contract, slashing.GetAuthority()})
	evidence.RouteToContract(evidenceServer{contract})
	return contract
}

// Activation describes the contract for an upgrade. It must be activated
// together with x-staking, which it calls. store is x/slashing's store, which
// activation empties. The records in x/evidence's store stay there unread.
func Activation(
	wasm *wasmkeeper.Keeper, slashing slashingkeeper.Keeper, evidence evidencekeeper.Keeper,
	store storetypes.StoreKey, code []byte,
) xcontract.Contract[xcontract.None] {
	return xcontract.Contract[xcontract.None]{
		Wasm:    wasm,
		Role:    Role,
		Label:   "x-slashing",
		Creator: authtypes.NewModuleAddress("x-slashing"),
		Code:    code,
		Fields:  []xcontract.Field{{Key: "authority", Value: slashing.GetAuthority()}},
		Store:   store,
		// Every record moves or is dropped. The mapping fails on unknown keys.
		LegacyPrefixes: [][]byte{nil},
		Instantiate: func(ctx sdk.Context) (map[string]any, error) {
			return map[string]any{
				"params":        newContractParams(slashing.GetParams(ctx)),
				"signing_infos": []any{}, "evidence": []any{},
			}, nil
		},
		Records: func(ctx sdk.Context, emit xcontract.Emit) error {
			// After a restart from an exported genesis the contract's own state
			// is complete. Its info records differ from the native form, which
			// holds the offsets of validators that are being counted.
			if _, active := wasm.XContract(ctx, Role); active {
				return nil
			}
			if err := mapping.SlashingRecords(store)(ctx, emit); err != nil {
				return err
			}
			return evidenceRecords(ctx, evidence, emit)
		},
	}
}

func evidenceRecords(ctx sdk.Context, keeper evidencekeeper.Keeper, emit xcontract.Emit) error {
	for _, item := range keeper.GetAllEvidence(ctx) {
		native, ok := item.(*evidencetypes.Equivocation)
		if !ok {
			return fmt.Errorf("evidence %s has type %T", hex.EncodeToString(item.Hash()), item)
		}
		value, err := json.Marshal(equivocation{
			native.GetConsensusAddress(), native.Height, toNanoseconds(native.Time), native.Power,
		})
		if err != nil {
			return err
		}
		if err := emit(mapping.MapKey("evidence", item.Hash()), value); err != nil {
			return err
		}
	}
	return nil
}
