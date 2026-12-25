package tx_test

import (
	"testing"

	"cosmossdk.io/depinject"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	authtestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/testutil"
	txconfig "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx/config"
)

// InjectedTxInputs captures the dependencies selected by the transaction
// configuration provider for the SDK test app.
type InjectedTxInputs struct {
	Inputs txconfig.TxInputs
}

func TestTxProviderInjection(t *testing.T) {
	var in InjectedTxInputs
	var txCfg client.TxConfig
	require.NoError(t, depinject.Inject(depinject.Configs(
		authtestutil.AppConfig,
		depinject.ProvideInModule("tx", CaptureTxInputs),
	), &in, &txCfg))
	require.NotNil(t, in.Inputs.AccountKeeper)
	require.NotNil(t, in.Inputs.BankKeeper)
	require.NotNil(t, txCfg.NewTxBuilder())
}

// CaptureTxInputs exposes module-scoped injected dependencies for assertions
// without replacing the application transaction-configuration provider.
func CaptureTxInputs(inputs txconfig.TxInputs) InjectedTxInputs {
	return InjectedTxInputs{inputs}
}
