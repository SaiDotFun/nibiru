package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

// TestRetiredFeegrantTxDecodes checks that a tx carrying feegrant messages,
// as found in blocks from before the module's removal, still encodes and
// decodes with the app's tx config, while nothing routes those messages, the
// module has no store, and its genesis is gone.
func TestRetiredFeegrantTxDecodes(t *testing.T) {
	nibiru, _ := testapp.NewNibiruTestAppAndContext()
	granter, grantee := testutil.NewAccAddress(), testutil.NewAccAddress()
	grant, err := feegrant.NewMsgGrantAllowance(&feegrant.BasicAllowance{}, granter, grantee)
	require.NoError(t, err)
	revoke := feegrant.NewMsgRevokeAllowance(granter, grantee)

	txCfg := nibiru.GetTxConfig()
	builder := txCfg.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(grant, &revoke))
	builder.SetFeeGranter(granter)
	bz, err := txCfg.TxEncoder()(builder.GetTx())
	require.NoError(t, err)

	decoded, err := txCfg.TxDecoder()(bz)
	require.NoError(t, err)
	msgs := decoded.GetMsgs()
	require.Len(t, msgs, 2)
	got, ok := msgs[0].(*feegrant.MsgGrantAllowance)
	require.True(t, ok)
	allowance, err := got.GetFeeAllowanceI()
	require.NoError(t, err)
	require.IsType(t, &feegrant.BasicAllowance{}, allowance)
	require.Equal(t, granter, decoded.(sdk.FeeTx).FeeGranter())

	for name, expected := range map[string]txtypes.MsgResponse{
		"GrantAllowance":  &feegrant.MsgGrantAllowanceResponse{},
		"RevokeAllowance": &feegrant.MsgRevokeAllowanceResponse{},
	} {
		var response txtypes.MsgResponse
		wire := &codectypes.Any{TypeUrl: "/cosmos.feegrant.v1beta1.Msg" + name + "Response"}
		require.NoError(t, nibiru.InterfaceRegistry().UnpackAny(wire, &response))
		require.IsType(t, expected, response)
	}
	for _, msg := range msgs {
		require.Nil(t, nibiru.MsgServiceRouter().Handler(msg))
	}
	for _, key := range nibiru.GetStoreKeys() {
		require.NotEqual(t, feegrant.StoreKey, key.Name())
	}
	require.NotContains(t, app.ModuleBasics, feegrant.ModuleName)
	require.NotContains(t, nibiru.DefaultGenesis(), feegrant.ModuleName)
	for _, method := range []string{"Allowance", "Allowances", "AllowancesByGranter"} {
		require.Nil(t, nibiru.GRPCQueryRouter().Route("/cosmos.feegrant.v1beta1.Query/"+method))
	}
}

func TestRejectFeeGranterInTransactionEnvelope(t *testing.T) {
	chain, _ := testapp.NewNibiruTestAppAndContext()
	sender, other := testutil.NewAccAddress(), testutil.NewAccAddress()
	cfg := chain.GetTxConfig()
	for _, granter := range []string{sender.String(), other.String(), "malformed"} {
		b := cfg.NewTxBuilder()
		require.NoError(t, b.SetMsgs(banktypes.NewMsgSend(sender, other, sdk.NewCoins(sdk.NewInt64Coin("unibi", 1)))))
		b.SetGasLimit(100000)
		b.GetTx().(interface{ GetProtoTx() *txtypes.Tx }).GetProtoTx().AuthInfo.Fee.Granter = granter
		bz, err := cfg.TxEncoder()(b.GetTx())
		require.NoError(t, err)
		result := chain.CheckTx(abci.RequestCheckTx{Tx: bz})
		require.Contains(t, result.Log, "fee grants are not enabled")
	}
}

func TestEthereumRejectsFeeGranter(t *testing.T) {
	deps := evmtest.NewTestDeps()
	cfg := deps.App.GetTxConfig()
	for _, granter := range []string{deps.Sender.NibiruAddr.String(), evmtest.NewEthPrivAcc().NibiruAddr.String(), "malformed"} {
		b := cfg.NewTxBuilder()
		msg := evmtest.HappyTransferTx(&deps, 0)
		require.NoError(t, msg.Sign(deps.GethSigner(), deps.Sender.KeyringSigner))
		tx, err := msg.BuildTx(b, "unibi")
		require.NoError(t, err)
		tx.(interface{ GetProtoTx() *txtypes.Tx }).GetProtoTx().AuthInfo.Fee.Granter = granter
		bz, err := cfg.TxEncoder()(tx)
		require.NoError(t, err)
		decoded, err := cfg.TxDecoder()(bz)
		require.NoError(t, err)
		require.True(t, evm.IsEthTx(decoded))
		res := deps.App.CheckTx(abci.RequestCheckTx{Tx: bz})
		require.NotZero(t, res.Code)
		require.Contains(t, res.Log, "fee grants are not enabled")
	}
}
