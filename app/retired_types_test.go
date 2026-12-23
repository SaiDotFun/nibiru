package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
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
