package server

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

func TestFlatFlagsAreRefusedOnLiveChains(t *testing.T) {
	type refused struct{ store, copy bool }
	for chainID, want := range map[string]refused{
		cmttypes.NibiruMainnetChainID: {store: true, copy: true},
		"nibiru-testnet-1":            {store: true, copy: true},
		"nibiru-testnet-2":            {store: true, copy: true},
		"nibiru-testnet-3":            {store: true, copy: true},
		"nibiru-devnet-1":             {store: true},
		"another-chain-1":             {store: true},
		"my-nibiru-localnet-0":        {store: true},
		"nibiru-localnet-0":           {},
	} {
		for _, embedded := range []bool{true, false} {
			ctx := sdkserver.NewDefaultContext()
			ctx.Config.SetRoot(t.TempDir())
			require.NoError(t, os.MkdirAll(filepath.Dir(ctx.Config.GenesisFile()), 0o755))
			require.NoError(t, (&cmttypes.GenesisDoc{ChainID: chainID}).SaveAs(ctx.Config.GenesisFile()))
			ctx.Viper.Set(flags.FlagChainID, chainID)
			if embedded {
				// The genesis file decides, whatever --chain-id says.
				ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
			}
			require.NoError(t, checkFlatChain(ctx, embedded), "no flag is set")

			for _, tc := range []struct {
				flags   []string // the first one is named in the error
				refused bool
			}{
				{[]string{flatshadow.SwitchFlag}, want.store},
				{[]string{flatshadow.SwitchFlag, flatshadow.Flag}, want.store},
				{[]string{flatshadow.StoreFlag}, want.store},
				{[]string{flatshadow.Flag}, want.copy},
			} {
				for _, flag := range tc.flags {
					ctx.Viper.Set(flag, 8) // true for the other flags
				}
				err := checkFlatChain(ctx, embedded)
				if tc.refused {
					require.ErrorContains(t, err, "--"+tc.flags[0]+" cannot be used on "+chainID)
				} else {
					require.NoError(t, err)
				}
				for _, flag := range tc.flags {
					ctx.Viper.Set(flag, 0)
				}
			}
		}
	}
}

func TestFlatStoreNeedsAReadableGenesis(t *testing.T) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Viper.Set(flatshadow.StoreFlag, true)
	require.ErrorContains(t, checkFlatChain(ctx, true), "read chain ID from genesis")
}

func TestScheduledIgnoresLocalOverrides(t *testing.T) {
	if !flatshadow.ScheduledEnabled() {
		t.Skip("requires the scheduled localnet successor")
	}
	ctx := sdkserver.NewDefaultContext()
	ctx.Viper.Set(flags.FlagHome, t.TempDir())
	ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
	ctx.Viper.Set(sdkserver.FlagUnsafeSkipUpgrades, []int{8})
	ctx.Viper.Set(flatshadow.SwitchFlag, int64(15))
	ctx.Viper.Set(flatshadow.StoreFlag, true)
	ctx.Viper.Set(flatshadow.Flag, true)
	require.NoError(t, chooseStore(ctx, true))
	require.Equal(t, []int{8}, ctx.Viper.GetIntSlice(sdkserver.FlagUnsafeSkipUpgrades), "the keeper filters skips by plan name")
	require.Zero(t, ctx.Viper.GetInt64(flatshadow.SwitchFlag))
	require.False(t, ctx.Viper.GetBool(flatshadow.StoreFlag))
	require.False(t, ctx.Viper.GetBool(flatshadow.Flag))
}
