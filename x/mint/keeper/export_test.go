package keeper

import (
	"encoding/binary"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

var RunContractEpoch = Hooks.runContractEpoch

// lossyState carries a value the contract never sees, so the state the
// contract stores differs from the snapshot after instantiation.
type lossyState struct {
	contractState
	Lost uint64 `json:"-"`
}

func (s lossyState) Marshal() ([]byte, error) {
	bz, err := s.contractState.Marshal()
	return binary.BigEndian.AppendUint64(bz, s.Lost), err
}

// LossyContract is the x-mint contract with a snapshot the contract cannot
// store in full.
func (k Keeper) LossyContract() xcontract.Contract[lossyState] {
	c := k.Contract()
	return xcontract.Contract[lossyState]{
		Wasm: c.Wasm, Role: c.Role, Label: c.Label, Creator: c.Creator, Code: c.Code,
		Fields: c.Fields, Store: c.Store, LegacyKeys: c.LegacyKeys,
		Snapshot: func(ctx sdk.Context) (lossyState, error) {
			state, err := c.Snapshot(ctx)
			return lossyState{state, 1}, err
		},
	}
}
