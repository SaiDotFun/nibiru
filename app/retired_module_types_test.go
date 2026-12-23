package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
)

// retiredDecodeConfigs returns the standalone encoding config and the codecs
// of a built app: both must know the retired types.
func retiredDecodeConfigs() map[string]app.EncodingConfig {
	nibiru, _ := testapp.NewNibiruTestAppAndContext()
	return map[string]app.EncodingConfig{
		"encoding config": app.MakeEncodingConfig(),
		"app": {
			InterfaceRegistry: nibiru.InterfaceRegistry(),
			Codec:             nibiru.AppCodec(),
			TxConfig:          nibiru.GetTxConfig(),
			Amino:             nibiru.LegacyAmino(),
		},
	}
}

// Past transactions carrying crisis or oracle messages must still decode,
// and a new oracle message must fail ValidateBasic.
func TestRetiredCrisisOracleMsgsDecode(t *testing.T) {
	addr := sdk.AccAddress(make([]byte, 20)).String()
	msgs := []sdk.Msg{
		&oracletypes.MsgAggregateExchangeRateVote{
			Salt: "1", ExchangeRates: "(ubtc:uusd,1.0)", Feeder: addr,
			Validator: sdk.ValAddress(make([]byte, 20)).String(),
		},
		&oracletypes.MsgAggregateExchangeRatePrevote{Hash: "00", Feeder: addr},
		&crisistypes.MsgVerifyInvariant{Sender: addr, InvariantModuleName: "bank"},
	}
	for name, cfg := range retiredDecodeConfigs() {
		t.Run(name, func(t *testing.T) {
			for _, msg := range msgs {
				b := cfg.TxConfig.NewTxBuilder()
				require.NoError(t, b.SetMsgs(msg))
				bz, err := cfg.TxConfig.TxEncoder()(b.GetTx())
				require.NoError(t, err)

				tx, err := cfg.TxConfig.TxDecoder()(bz)
				require.NoError(t, err, "%T", msg)
				got := tx.GetMsgs()
				require.Len(t, got, 1)
				require.Equal(t, msg, got[0])
				require.Equal(t, addr, got[0].GetSigners()[0].String())
			}
		})
	}
	for _, msg := range msgs[:2] {
		require.ErrorIs(t, msg.ValidateBasic(), oracletypes.ErrOracleRetired)
	}
}
