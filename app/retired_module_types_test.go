package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	govv1beta1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
	paramproposal "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types/proposal"

	"github.com/NibiruChain/nibiru/v2/app"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
)

// Past transactions carrying retired messages must still decode, and a new
// transaction carrying one must fail ValidateBasic.
func TestRetiredMsgsDecodeAndAreRejected(t *testing.T) {
	enc := app.MakeEncodingConfig()
	addr := sdk.AccAddress(make([]byte, 20)).String()
	msgs := []sdk.Msg{
		&oracletypes.MsgAggregateExchangeRateVote{
			Salt: "1", ExchangeRates: "(ubtc:uusd,1.0)", Feeder: addr,
			Validator: sdk.ValAddress(make([]byte, 20)).String(),
		},
		&oracletypes.MsgAggregateExchangeRatePrevote{Hash: "00", Feeder: addr},
		&crisistypes.MsgVerifyInvariant{Sender: addr, InvariantModuleName: "bank"},
	}
	for _, msg := range msgs {
		b := enc.TxConfig.NewTxBuilder()
		require.NoError(t, b.SetMsgs(msg))
		bz, err := enc.TxConfig.TxEncoder()(b.GetTx())
		require.NoError(t, err)

		tx, err := enc.TxConfig.TxDecoder()(bz)
		require.NoError(t, err, "%T", msg)
		got := tx.GetMsgs()
		require.Len(t, got, 1)
		require.Equal(t, sdk.MsgTypeURL(msg), sdk.MsgTypeURL(got[0]))
		require.Equal(t, addr, got[0].GetSigners()[0].String())
	}
	for _, msg := range msgs[:2] {
		require.ErrorIs(t, msg.ValidateBasic(), oracletypes.ErrOracleRetired)
	}
}

// Stored governance proposals with a params change still unpack.
func TestRetiredParamChangeProposalUnpacks(t *testing.T) {
	enc := app.MakeEncodingConfig()
	content := paramproposal.NewParameterChangeProposal("t", "d",
		[]paramproposal.ParamChange{{Subspace: "transfer", Key: "SendEnabled", Value: "false"}})
	anyContent, err := codectypes.NewAnyWithValue(content)
	require.NoError(t, err)
	bz, err := enc.Codec.MarshalJSON(anyContent)
	require.NoError(t, err)

	var back codectypes.Any
	require.NoError(t, enc.Codec.UnmarshalJSON(bz, &back))
	var got govv1beta1.Content
	require.NoError(t, enc.InterfaceRegistry.UnpackAny(&back, &got))
	require.Equal(t, content.Title, got.GetTitle())
}
