package keeper

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func (k Keeper) validateContractJSON(ctx sdk.Context, msg []byte) error {
	if k.strictContractJSON == nil || !k.strictContractJSON(ctx) {
		return nil
	}
	return types.ValidateContractJSON(msg)
}

// ContractJSONDecorator checks Wasm payloads at transaction admission and
// proposal verification. The keeper also checks payloads received from
// contracts or other modules that bypass the ante chain.
type ContractJSONDecorator struct {
	Active func(sdk.Context, bool) bool
}

func (d ContractJSONDecorator) AnteHandle(ctx sdk.Context, tx sdk.Tx, simulate bool, next sdk.AnteHandler) (sdk.Context, error) {
	if d.Active != nil && d.Active(ctx, simulate) {
		if err := validateTxContractJSON(tx.GetMsgs()); err != nil {
			return ctx, err
		}
	}
	return next(ctx, tx, simulate)
}

func validateTxContractJSON(msgs []sdk.Msg) error {
	for _, msg := range msgs {
		var payload types.RawContractMessage
		switch msg := msg.(type) {
		case *types.MsgInstantiateContract:
			payload = msg.Msg
		case *types.MsgInstantiateContract2:
			payload = msg.Msg
		case *types.MsgExecuteContract:
			payload = msg.Msg
		case *types.MsgMigrateContract:
			payload = msg.Msg
		case *types.MsgSudoContract:
			payload = msg.Msg
		case *types.MsgStoreAndInstantiateContract:
			payload = msg.Msg
		case *types.MsgStoreAndMigrateContract:
			payload = msg.Msg
		case *authz.MsgExec:
			nested, err := msg.GetMessages()
			if err != nil {
				return err
			}
			if err := validateTxContractJSON(nested); err != nil {
				return err
			}
			continue
		case *gov.MsgSubmitProposal:
			nested, err := msg.GetMsgs()
			if err != nil {
				return err
			}
			if err := validateTxContractJSON(nested); err != nil {
				return err
			}
			continue
		default:
			continue
		}
		if err := types.ValidateContractJSON(payload); err != nil {
			return err
		}
	}
	return nil
}
