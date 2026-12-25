package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

func TestScheduledIgnoresLocalOverrides(t *testing.T) {
	if len(stagedCommands()) != 0 && !flatshadow.ScheduledEnabled() {
		t.Skip("a staged trial without a scheduled upgrade follows its flags")
	}
	ctx := sdkserver.NewDefaultContext()
	ctx.Viper.Set(flags.FlagHome, t.TempDir())
	ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
	ctx.Viper.Set(sdkserver.FlagUnsafeSkipUpgrades, []int{8})
	ctx.Viper.Set(flatshadow.SwitchFlag, int64(15))
	ctx.Viper.Set(flatshadow.StoreFlag, true)
	ctx.Viper.Set(flatshadow.Flag, true)
	ctx.Viper.Set(flatshadow.OldHeightsFlag, true)
	require.NoError(t, chooseStore(ctx, true))
	require.Equal(t, []int{8}, ctx.Viper.GetIntSlice(sdkserver.FlagUnsafeSkipUpgrades), "the keeper filters skips by plan name")
	require.False(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
	require.False(t, ctx.Viper.GetBool(flatshadow.OldHeightsFlag))
	if len(stagedCommands()) != 0 { // an ordinary build never reads these
		require.Zero(t, ctx.Viper.GetInt64(flatshadow.SwitchFlag))
		require.False(t, ctx.Viper.GetBool(flatshadow.Flag))
	}
}
