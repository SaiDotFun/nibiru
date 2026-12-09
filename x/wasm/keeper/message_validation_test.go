package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type contractJSONTestTx struct {
	sdk.Tx
	msgs []sdk.Msg
}

func (tx contractJSONTestTx) GetMsgs() []sdk.Msg { return tx.msgs }

func TestContractJSONValidationAtActivation(t *testing.T) {
	activation := func(ctx sdk.Context) bool { return ctx.BlockHeight() >= 100 }
	d := ContractJSONDecorator{Active: func(ctx sdk.Context, _ bool) bool { return activation(ctx) }}
	k := Keeper{strictContractJSON: activation}
	var ctx sdk.Context

	nextCalled := false
	next := func(ctx sdk.Context, tx sdk.Tx, simulate bool) (sdk.Context, error) {
		nextCalled = true
		return ctx, nil
	}
	msg := &types.MsgExecuteContract{Msg: types.RawContractMessage(`{"hello":{"label":"café"}}`)}
	authzExec := authz.NewMsgExec(sdk.AccAddress{1}, []sdk.Msg{msg})
	proposal, err := gov.NewMsgSubmitProposal([]sdk.Msg{&authzExec}, nil, "", "", "Title", "Summary")
	require.NoError(t, err)
	tx := contractJSONTestTx{msgs: []sdk.Msg{proposal}}

	_, err = d.AnteHandle(ctx.WithBlockHeight(100), tx, false, next)
	require.NoError(t, err)
	require.True(t, nextCalled)

	msg.Msg = types.RawContractMessage(`{"label":"first","label":"second"}`)
	// The nested transaction and the direct keeper path follow the same
	// activation boundary.
	_, err = d.AnteHandle(ctx.WithBlockHeight(99), tx, false, next)
	require.NoError(t, err)
	require.NoError(t, k.validateContractJSON(ctx.WithBlockHeight(99), msg.Msg))
	nextCalled = false
	_, err = d.AnteHandle(ctx.WithBlockHeight(100), tx, false, next)
	require.ErrorIs(t, err, types.ErrInvalid)
	require.False(t, nextCalled)
	require.ErrorIs(t, k.validateContractJSON(ctx.WithBlockHeight(100), msg.Msg), types.ErrInvalid)
}
