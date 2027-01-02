package auth_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sdkapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
)

func TestItCreatesModuleAccountOnInitBlock(t *testing.T) {
	app := sdkapp.NewWithConfig(t, sdkapp.Config{AtGenesis: true})
	accountKeeper := app.AccountKeeper
	ctx := app.NewContext(false, tmproto.Header{})
	acc := accountKeeper.GetAccount(ctx, types.NewModuleAddress(types.FeeCollectorName))
	require.NotNil(t, acc)
}
