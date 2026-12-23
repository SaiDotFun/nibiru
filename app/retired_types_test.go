package app_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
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

	for _, msg := range msgs {
		require.Nil(t, nibiru.MsgServiceRouter().Handler(msg))
	}
	for _, key := range nibiru.GetStoreKeys() {
		require.NotEqual(t, feegrant.StoreKey, key.Name())
	}
	require.NotContains(t, app.ModuleBasics, feegrant.ModuleName)
}
