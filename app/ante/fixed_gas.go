package ante

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"

	"github.com/NibiruChain/nibiru/v2/app/keepers"
	"github.com/NibiruChain/nibiru/v2/x/nutil/set"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
)

const (
	ZeroTxGas = 0 // Zero gas setting added for whitelisted Wasm contracts
)

var (
	_ sdk.AnteDecorator = AnteDecZeroGasActors{}
)

// AnteDecZeroGasActors checks for Wasm execute contract calls from a set of
// known senders to the whitelisted contract(s), giving those transactions zero
// gas costs using a fixed gas meter.
type AnteDecZeroGasActors struct {
	keepers.PublicKeepers
}

func (anteDec AnteDecZeroGasActors) AnteHandle(
	ctx sdk.Context,
	tx sdk.Tx,
	simulate bool,
	next sdk.AnteHandler,
) (newCtx sdk.Context, err error) {
	if !IsZeroGasActorTx(tx, anteDec.SudoKeeper.GetZeroGasActors(ctx)) {
		return next(ctx, tx, simulate)
	}

	newCtx = ctx.WithGasMeter(NewFixedGasMeter(ZeroTxGas))
	return next(newCtx, tx, simulate)
}

// IsZeroGasActorTx reports whether tx qualifies for [AnteDecZeroGasActors]:
// the first message's first signer is a zero-gas sender and every message is a
// Wasm execute call to a zero-gas contract.
func IsZeroGasActorTx(tx sdk.Tx, zeroGasActors sudo.ZeroGasActors) bool {
	if len(zeroGasActors.Senders) == 0 || len(zeroGasActors.Contracts) == 0 {
		return false
	}

	zeroGasSenders := set.New(zeroGasActors.Senders...)
	zeroGasContracts := set.New(zeroGasActors.Contracts...)

	msgs := tx.GetMsgs()
	if len(msgs) == 0 {
		return false
	}
	for idx, msg := range msgs {
		if idx == 0 {
			signers := msg.GetSigners()
			if len(signers) == 0 {
				return false
			}
			fromAddr := signers[0]
			if !zeroGasSenders.Has(fromAddr.String()) {
				return false
			}
		}

		msgExec, ok := msg.(*wasm.MsgExecuteContract)
		if !ok {
			return false
		}

		if !zeroGasContracts.Has(msgExec.Contract) {
			return false
		}
	}
	return true
}
