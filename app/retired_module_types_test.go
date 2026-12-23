package app_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	govv1 "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	paramproposal "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types/proposal"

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

// A stored gov proposal that wraps a params change must still decode, as gov
// does when it reads proposals from its store.
func TestRetiredParamChangeProposalDecodes(t *testing.T) {
	content := paramproposal.NewParameterChangeProposal("t", "d",
		[]paramproposal.ParamChange{{Subspace: "transfer", Key: "SendEnabled", Value: "false"}})
	authority := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	legacy, err := govv1.NewLegacyContent(content, authority)
	require.NoError(t, err)
	now := time.Unix(1_700_000_000, 0).UTC()
	proposal, err := govv1.NewProposal([]sdk.Msg{legacy}, 7, now, now, "", "t", "d",
		sdk.AccAddress(make([]byte, 20)))
	require.NoError(t, err)

	for name, cfg := range retiredDecodeConfigs() {
		t.Run(name, func(t *testing.T) {
			bz, err := cfg.Codec.Marshal(&proposal)
			require.NoError(t, err)
			var stored govv1.Proposal
			require.NoError(t, cfg.Codec.Unmarshal(bz, &stored))
			msgs, err := stored.GetMsgs()
			require.NoError(t, err)
			require.Len(t, msgs, 1)
			got, err := govv1.LegacyContentFromMessage(msgs[0].(*govv1.MsgExecLegacyContent))
			require.NoError(t, err)
			require.Equal(t, content, got)
		})
	}
}
