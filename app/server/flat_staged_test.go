//go:build pebbledb && nibiru_flat_staged

package server

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// newAnyApp chooses the store as nibid does.
func newAnyApp(logger log.Logger, db dbm.DB, w io.Writer, opts types.AppOptions) types.Application {
	if flat, _ := opts.Get(flatshadow.StoreFlag).(bool); flat {
		return newFlatApp(logger, db, w, opts)
	}
	a := flatApp{base: baseapp.NewBaseApp("iavl", logger, db, nil), key: storetypes.NewKVStoreKey("a")}
	a.base.MountStores(append(planStores(), a.key)...)
	if err := a.base.LoadLatestVersion(); err != nil {
		panic(err)
	}
	return a
}

// switchedNode was killed after the live switch at height 5 was recorded and
// before it opened flat.db. application.db and consensus are at height 4.
func switchedNode(t *testing.T) *sdkserver.Context {
	ctx := sdkserver.NewDefaultContext()
	ctx.Config.SetRoot(t.TempDir())
	ctx.Config.DBBackend = string(dbm.PebbleDBBackend)
	ctx.Viper.Set("app-db-backend", string(dbm.PebbleDBBackend))
	ctx.Viper.Set("home", ctx.Config.RootDir)
	data := filepath.Join(ctx.Config.RootDir, "data")
	require.NoError(t, os.MkdirAll(data, 0o755))
	openApp := func() (dbm.DB, error) { return dbm.NewDB("application", dbm.PebbleDBBackend, data) }
	db, err := openApp()
	require.NoError(t, err)
	hashes := newAnyApp(ctx.Logger, db, nil, ctx.Viper).(flatApp).run(4)
	require.NoError(t, db.Close())
	writeConsensus(t, ctx, hashes, 4, 0)

	flat, err := flatshadow.ChooseStore(t.Context(), data, 5, false, openApp, ctx.Logger)
	require.NoError(t, err)
	require.True(t, flat)
	require.NoFileExists(t, filepath.Join(data, "flat-store.used"), "it comes with the first start")
	return ctx
}

// Rolling back the old application.db here would leave flat.db a block ahead of
// the block store, and the node could not start again.
func TestCommandsRefuseAnUnfinishedSwitch(t *testing.T) {
	export := func(
		log.Logger, dbm.DB, io.Writer, int64, bool, []string, types.AppOptions, []string,
	) (types.ExportedApp, error) {
		panic("application.db was opened")
	}
	for _, name := range []string{"rollback", "export", "prune", "tendermint bootstrap-state"} {
		t.Run(name, func(t *testing.T) {
			ctx := switchedNode(t)
			require.NoError(t, os.MkdirAll(filepath.Dir(ctx.Config.GenesisFile()), 0o755))
			require.NoError(t, (&cmttypes.GenesisDoc{ChainID: "nibiru-localnet-0"}).SaveAs(ctx.Config.GenesisFile()))
			cmd := nodeCommand(t, name, newAnyApp, export)
			if cmd.Flags().Lookup("home") != nil {
				require.NoError(t, cmd.Flags().Set("home", ctx.Config.RootDir))
			}
			if name == "rollback" {
				require.NoError(t, cmd.Flags().Set("hard", "true"))
			}
			cmd.SetContext(context.WithValue(t.Context(), sdkserver.ServerContextKey, ctx))
			err := cmd.RunE(cmd, nil)
			require.Equal(t, [3]int64{4, 4, 4}, heights(t, ctx), "application, consensus state, last block")
			if name == "rollback" {
				// It works on flat.db, which has nothing below the last IAVL block.
				require.ErrorContains(t, err, "nothing was rolled back in consensus")
			} else {
				require.ErrorContains(t, err, "does not support the flat store yet")
			}
		})
	}
}

// The node can reach the switch height before startup has finished.
func TestASwitchThatIsAlreadyDueStopsTheNode(t *testing.T) {
	trial := newStagedTrial()
	failed := errors.New("the handshake failed")
	require.Equal(t, failed, trial.orSwitch(failed))
	close(trial.due)
	require.Equal(t, sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}, trial.orSwitch(failed))
	require.Equal(t, sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}, trial.waitForStop(nil, nil, nil))

	// Only the switch is an exit code of the process. Signals exit with 0.
	require.Equal(t, sdkserver.ErrorCode{Code: 75}, stagedExit(&cobra.Command{}, sdkserver.ErrorCode{Code: 75}))
	require.NoError(t, stagedExit(&cobra.Command{}, sdkserver.ErrorCode{Code: 143}))
}

// A stop that hangs must not leave the node up without making blocks.
func TestTheSwitchEndsAProcessThatDoesNotStop(t *testing.T) {
	switchDue, code := make(chan struct{}), make(chan int, 1)
	stopForSwitch(switchDue, 50*time.Millisecond, func(c int) { code <- c }, log.NewNopLogger())
	select {
	case <-switchDue:
	default:
		t.Fatal("the stop was not requested at once")
	}
	require.Empty(t, code, "it has time to stop in order")
	select {
	case got := <-code:
		require.Equal(t, flatshadow.SwitchExitCode, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the process stays up")
	}
}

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
