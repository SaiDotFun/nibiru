package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	vestingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/vesting/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

// TestRetiredMsgsDecode checks that transactions holding authz and devgas
// messages, as found in old blocks, still decode with both the app's tx
// config and the standalone encoding config.
func TestRetiredMsgsDecode(t *testing.T) {
	from, to := testutil.NewAccAddress(), testutil.NewAccAddress()
	send := &banktypes.MsgSend{
		FromAddress: from.String(), ToAddress: to.String(),
		Amount: sdk.NewCoins(sdk.NewInt64Coin("unibi", 1)),
	}
	exec := authz.NewMsgExec(to, []sdk.Msg{send})
	register := &devgastypes.MsgRegisterFeeShare{
		ContractAddress:   testutil.NewAccAddress().String(),
		DeployerAddress:   from.String(),
		WithdrawerAddress: to.String(),
	}
	msgs := []sdk.Msg{&exec, register}

	deps := evmtest.NewTestDeps()
	configs := map[string]app.EncodingConfig{
		"encoding config": app.MakeEncodingConfig(),
		"app": {
			InterfaceRegistry: deps.App.InterfaceRegistry(),
			Codec:             deps.App.AppCodec(),
			TxConfig:          deps.App.GetTxConfig(),
			Amino:             deps.App.LegacyAmino(),
		},
	}
	for name, cfg := range configs {
		t.Run(name, func(t *testing.T) {
			builder := cfg.TxConfig.NewTxBuilder()
			require.NoError(t, builder.SetMsgs(msgs...))
			bz, err := cfg.TxConfig.TxEncoder()(builder.GetTx())
			require.NoError(t, err)

			tx, err := cfg.TxConfig.TxDecoder()(bz)
			require.NoError(t, err)
			got := tx.GetMsgs()
			require.Len(t, got, 2)
			gotExec, ok := got[0].(*authz.MsgExec)
			require.True(t, ok)
			inner, err := gotExec.GetMessages()
			require.NoError(t, err)
			require.Equal(t, send, inner[0])
			require.Equal(t, register, got[1])

			// Amino JSON, used by legacy sign modes, also knows the types.
			_, err = cfg.Amino.MarshalJSON(register)
			require.NoError(t, err)
			_, err = cfg.Amino.MarshalJSON(&exec)
			require.NoError(t, err)
		})
	}
}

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

	for _, msg := range msgs {
		require.Nil(t, nibiru.MsgServiceRouter().Handler(msg))
	}
	for _, key := range nibiru.GetStoreKeys() {
		require.NotEqual(t, feegrant.StoreKey, key.Name())
	}
	require.NotContains(t, app.ModuleBasics, feegrant.ModuleName)
}

// TestVestingTypesStayUnregistered checks that vesting messages and accounts
// still fail to decode, as they always have on Nibiru: a vesting tx is
// rejected before the ante handler charges fees or raises the sequence.
func TestVestingTypesStayUnregistered(t *testing.T) {
	nibiru, _ := testapp.NewNibiruTestAppAndContext()
	from, to := testutil.NewAccAddress(), testutil.NewAccAddress()
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 10))
	create := vestingtypes.NewMsgCreateVestingAccount(from, to, coins, 2_000_000_000, false)

	txCfg := nibiru.GetTxConfig()
	builder := txCfg.NewTxBuilder()
	require.NoError(t, builder.SetMsgs(create))
	bz, err := txCfg.TxEncoder()(builder.GetTx())
	require.NoError(t, err)
	_, err = txCfg.TxDecoder()(bz)
	require.Error(t, err)

	account := vestingtypes.NewContinuousVestingAccount(
		authtypes.NewBaseAccountWithAddress(to), coins, 1_000_000_000, 2_000_000_000)
	packed, err := codectypes.NewAnyWithValue(account)
	require.NoError(t, err)
	var got authtypes.AccountI
	// Decode from bytes, as from the wire: NewAnyWithValue caches the value.
	wire := &codectypes.Any{TypeUrl: packed.TypeUrl, Value: packed.Value}
	require.ErrorContains(t, nibiru.InterfaceRegistry().UnpackAny(wire, &got),
		"no concrete type registered")
}
