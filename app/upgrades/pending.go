package upgrades

import (
	"encoding/json"
	"fmt"

	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// ReadPending decodes the committed plan before the application loads the
// next layout. Both IAVL and flat use the native or contract representation.
func ReadPending(get func(string, []byte) ([]byte, error)) (plan upgradetypes.Plan, err error) {
	contract, err := get(upgradetypes.StoreKey, []byte{0x04})
	if err != nil {
		return plan, err
	}
	if contract == nil {
		raw, err := get(upgradetypes.StoreKey, upgradetypes.PlanKey())
		if err != nil || raw == nil {
			return plan, err
		}
		return plan, plan.Unmarshal(raw)
	}
	raw, err := get(wasmtypes.StoreKey, append(wasmtypes.GetContractStorePrefix(contract), "pending"...))
	if err != nil {
		return plan, err
	}
	return DecodePending(raw)
}

// DecodePending reads the contract plan, including plans awaiting a height.
func DecodePending(raw []byte) (plan upgradetypes.Plan, err error) {
	if raw == nil {
		return plan, nil
	}
	var pending struct {
		Name   string `json:"name"`
		Info   string `json:"info"`
		Height *int64 `json:"block_height,string"` // null until a planned time has a height
	}
	if err := json.Unmarshal(raw, &pending); err != nil {
		return plan, fmt.Errorf("x-upgrade contract: %w", err)
	}
	if pending.Height != nil {
		plan.Name, plan.Height, plan.Info = pending.Name, *pending.Height, pending.Info
	}
	return plan, nil
}
