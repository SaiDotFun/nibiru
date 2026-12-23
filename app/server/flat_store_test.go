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
	for chainID, refused := range map[string]bool{
		cmttypes.NibiruMainnetChainID: true,
		"nibiru-testnet-1":            true,
		"nibiru-testnet-2":            true,
		"nibiru-testnet-3":            true,
		"nibiru-localnet-0":           false,
	} {
		for _, embedded := range []bool{true, false} {
			ctx := sdkserver.NewDefaultContext()
			ctx.Config.SetRoot(t.TempDir())
			require.NoError(t, os.MkdirAll(filepath.Dir(ctx.Config.GenesisFile()), 0o755))
			if embedded {
				// The genesis file decides, whatever --chain-id says.
				ctx.Viper.Set(flags.FlagChainID, "nibiru-localnet-0")
				require.NoError(t, (&cmttypes.GenesisDoc{ChainID: chainID}).SaveAs(ctx.Config.GenesisFile()))
			} else {
				ctx.Viper.Set(flags.FlagChainID, chainID)
			}
			require.NoError(t, checkFlatChain(ctx, embedded), "the flag is off")

			for _, flag := range []string{flatshadow.SwitchFlag, flatshadow.Flag, flatshadow.StoreFlag} {
				ctx.Viper.Set(flag, true)
				err := checkFlatChain(ctx, embedded)
				if refused {
					require.ErrorContains(t, err, "--"+flag+" cannot be used on "+chainID)
				} else {
					require.NoError(t, err)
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
