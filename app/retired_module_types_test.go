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

// Past transactions carrying crisis or oracle messages must still decode,
// and new messages must fail ValidateBasic.
func TestRetiredCrisisOracleMsgsDecode(t *testing.T) {
	chain, _ := testapp.NewNibiruTestAppAndContext()
	addr := sdk.AccAddress(make([]byte, 20)).String()
	msgs := []sdk.Msg{
		&oracletypes.MsgAggregateExchangeRateVote{
			Salt: "1", ExchangeRates: "(ubtc:uusd,1.0)", Feeder: addr,
			Validator: sdk.ValAddress(make([]byte, 20)).String(),
		},
		&oracletypes.MsgAggregateExchangeRatePrevote{Hash: "00", Feeder: addr},
		&oracletypes.MsgDelegateFeedConsent{Operator: sdk.ValAddress(make([]byte, 20)).String(), Delegate: addr},
		&oracletypes.MsgEditOracleParams{Sender: addr},
		&crisistypes.MsgUpdateParams{Authority: addr, ConstantFee: sdk.NewInt64Coin("unibi", 1)},
		&crisistypes.MsgVerifyInvariant{Sender: addr, InvariantModuleName: "bank"},
	}
	for _, msg := range msgs {
		require.Nil(t, chain.MsgServiceRouter().Handler(msg), "%T", msg)
	}
	for _, msg := range msgs[:4] {
		require.ErrorIs(t, msg.ValidateBasic(), oracletypes.ErrOracleRetired)
	}
	for _, msg := range msgs[4:] {
		require.ErrorIs(t, msg.ValidateBasic(), crisistypes.ErrCrisisRetired)
	}
	for name, cfg := range map[string]app.EncodingConfig{
		"encoding config": app.MakeEncodingConfig(),
		"app":             {TxConfig: chain.GetTxConfig(), Amino: chain.LegacyAmino()},
	} {
		t.Run(name, func(t *testing.T) {
			for _, msg := range msgs {
				// MsgEditOracleParams was only registered with protobuf.
				if _, protoOnly := msg.(*oracletypes.MsgEditOracleParams); !protoOnly {
					raw, err := cfg.Amino.Marshal(msg)
					require.NoError(t, err)
					var decoded sdk.Msg
					require.NoError(t, cfg.Amino.Unmarshal(raw, &decoded))
					require.Equal(t, msg, decoded)
				}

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
}

func TestRetiredCrisisDoesNotConsumeSequence(t *testing.T) {
	chain, err := testapp.NewHashChain(1)
	require.NoError(t, err)
	addr := chain.Addr(0)
	sequence := func() uint64 {
		return chain.App.AccountKeeper.GetAccount(chain.Ctx(), addr).GetSequence()
	}
	before := sequence()
	_, err = chain.Deliver(0, crisistypes.NewMsgVerifyInvariant(addr, "bank", "total-supply"))
	require.ErrorContains(t, err, "crisis module retired")
	require.Equal(t, before, sequence())
}
