//go:build nibiru_flat_staged

package server

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

func stagedCommands() []*cobra.Command { return []*cobra.Command{flatStatusCmd()} }

func addFlatFlags(cmd *cobra.Command) {
	cmd.Flags().Bool(flatshadow.Flag, false, "Build and follow a flat copy of the application state; the node keeps using IAVL. The copy needs 10 GiB of free disk space to start and deletes itself below 5 GiB. A slow disk delays a commit by at most 100 ms, and the last 100 commits by about 5 s in all; later blocks wait in memory. The copy is given up when 1000 blocks or 64 MiB wait there")
	cmd.Flags().Int64(flatshadow.SwitchFlag, 0, "With --"+flatshadow.Flag+": first height that runs on the flat store. The node exits with code 75 before it and switches when it is started again. A supervisor must restart it after a failure, as systemd does with Restart=on-failure or Restart=always. A node that is still catching up can exit with another failure instead; start it again as well. Keep application.db after the switch: with it and the blocks since, the node can rebuild a damaged flat store. Blocks are never pruned with min-retain-blocks = 0, so when to remove application.db is then your decision (localnet only)")
	cmd.Flags().Bool(flatshadow.CompareFlag, false, "With --"+flatshadow.SwitchFlag+": before the switch, compare the whole copy with application.db once more. The node is down meanwhile, for minutes with millions of records")
	cmd.Flags().Bool(flatshadow.OldHeightsFlag, false, "On the flat store: answer queries for heights before the switch from the node's old application.db, which must stay in place. No effect before the switch")
	cmd.Flags().Bool(flatshadow.StoreFlag, false, "Run the application on the flat store, which changes the app hash (localnet only)")
}

// checkFlatChain refuses the flat flags on chains that they would harm. The
// store has another app hash than the chain, so only a localnet may use it or
// switch to it. The copy changes nothing for the node, but it is untested at
// the size of mainnet and testnet. Remove it with the upgrade that activates
// the flat store.
func checkFlatChain(ctx *sdkserver.Context, embedded bool) error {
	if ctx.Viper.GetInt64(flatshadow.SwitchFlag) != 0 {
		return flatshadow.RequireLocalnet(flatshadow.SwitchFlag, ctx.Config.GenesisFile())
	}
	if ctx.Viper.GetBool(flatshadow.StoreFlag) {
		return flatshadow.RequireLocalnet(flatshadow.StoreFlag, ctx.Config.GenesisFile())
	}
	if !ctx.Viper.GetBool(flatshadow.Flag) {
		return nil
	}
	chainID := ctx.Viper.GetString(flags.FlagChainID)
	if embedded {
		genesis, err := cmttypes.GenesisDocFromFile(ctx.Config.GenesisFile())
		if err != nil {
			return fmt.Errorf("--%s: read chain ID from genesis: %w", flatshadow.Flag, err)
		}
		chainID = genesis.ChainID
	}
	if chainID == cmttypes.NibiruMainnetChainID || strings.HasPrefix(chainID, "nibiru-testnet-") {
		return fmt.Errorf("--%s cannot be used on %s yet", flatshadow.Flag, chainID)
	}
	return nil
}

// chooseStaged applies the local flat flags. It reports false on a scheduled
// successor, where the committed plan decides instead.
func chooseStaged(stopCtx context.Context, ctx *sdkserver.Context, embedded bool, dataDir string, openApp func() (dbm.DB, error)) (done bool, err error) {
	height := ctx.Viper.GetInt64(flatshadow.SwitchFlag)
	if flatshadow.ScheduledEnabled() {
		if height != 0 || ctx.Viper.GetBool(flatshadow.Flag) || ctx.Viper.GetBool(flatshadow.StoreFlag) {
			ctx.Logger.Info("ignoring local flat flags on the scheduled successor", "chain_id", ctx.Viper.GetString(flags.FlagChainID))
		}
		ctx.Viper.Set(flatshadow.SwitchFlag, int64(0))
		ctx.Viper.Set(flatshadow.Flag, false)
		return false, nil
	}
	if height != 0 && ctx.Viper.GetBool(flatshadow.StoreFlag) {
		return false, fmt.Errorf("--%s and --%s cannot be used together", flatshadow.StoreFlag, flatshadow.SwitchFlag)
	}
	if height != 0 && (height < 2 || !embedded) {
		return false, fmt.Errorf("--%s needs a height above 1 and --%s", flatshadow.SwitchFlag, WithTendermint)
	}
	flat, err := flatshadow.ChooseStore(stopCtx, dataDir, height, ctx.Viper.GetBool(flatshadow.CompareFlag), openApp, ctx.Logger)
	if err != nil {
		return false, err
	}
	if flat {
		ctx.Logger.Info("this node has switched to the flat store")
		ctx.Viper.Set(flatshadow.StoreFlag, true)
		ctx.Viper.Set(flatshadow.Flag, false)
	} else if height != 0 && !ctx.Viper.GetBool(flatshadow.Flag) {
		return false, fmt.Errorf("--%s needs --%s", flatshadow.SwitchFlag, flatshadow.Flag)
	} else if ctx.Viper.GetBool(flatshadow.StoreFlag) && ctx.Viper.GetBool(flatshadow.Flag) {
		return false, fmt.Errorf("--%s and --%s cannot be used together", flatshadow.StoreFlag, flatshadow.Flag)
	}
	return true, nil
}

// stagedOldHeights requires the old application.db, because a flag asked for it.
func stagedOldHeights(db dbm.DB, dataDir string) (both dbm.DB, done bool, err error) {
	if flatshadow.ScheduledEnabled() {
		return nil, false, nil
	}
	both, err = flatshadow.WithOldHeights(db, dataDir)
	if err != nil {
		return nil, true, errors.Join(err, db.Close())
	}
	return both, true, nil
}

// stagedTrial follows a running node and stops it before the switch height. due
// is closed after the last IAVL block, which can be before startup has finished.
type stagedTrial struct{ due chan struct{} }

func newStagedTrial() stagedTrial { return stagedTrial{make(chan struct{})} }

func (trial stagedTrial) start(ctx *sdkserver.Context, app types.Application, db dbm.DB, dataDir string) (stop func(), err error) {
	if !ctx.Viper.GetBool(flatshadow.Flag) {
		return func() {}, nil
	}
	logger := ctx.Logger
	switchAt := ctx.Viper.GetInt64(flatshadow.SwitchFlag)
	shadow, err := flatshadow.Start(app, db, dataDir, switchAt, logger)
	if err != nil {
		return nil, err
	}
	stop = func() {
		if err := shadow.Stop(); err != nil {
			logger.Error("failed to close the flat copy", "error", err.Error())
		}
	}
	if switchAt != 0 {
		// After the capture, so that the copy has the last block.
		if err := flatshadow.AttachGate(app, switchAt, func() {
			logger.Info("stopping to switch to the flat store; start the node again if no supervisor does", "height", switchAt, "exit_code", flatshadow.SwitchExitCode)
			if note := shadow.Note(); note != "" {
				logger.Error(note, "height", switchAt)
			}
			stopForSwitch(trial.due, switchStopLimit, os.Exit, logger)
		}); err != nil {
			stop()
			return nil, err
		}
	}
	return stop, nil
}

// stagedExit is what the process exits with. After a signal that is 0.
func stagedExit(cmd *cobra.Command, code sdkserver.ErrorCode) error {
	if code.Code != flatshadow.SwitchExitCode {
		return nil
	}
	cmd.SilenceUsage, cmd.SilenceErrors = true, true
	return code
}

// switchStopLimit is longer than an orderly stop takes: its servers and the flat
// copy have limits of their own, about 55 s in all.
const switchStopLimit = 2 * time.Minute

// stopForSwitch asks the start command to stop the node, and ends the process if
// it still runs after limit. Otherwise a node whose stop hangs would stay up
// without making blocks. The switch survives a kill at any point.
func stopForSwitch(switchDue chan<- struct{}, limit time.Duration, exit func(int), logger log.Logger) {
	close(switchDue)
	time.AfterFunc(limit, func() {
		logger.Error("the node did not stop for the switch in time; ending the process", "limit", limit.String())
		exit(flatshadow.SwitchExitCode)
	})
}

// orSwitch replaces an error of a node that has reached the switch height while
// it started. The handshake replays blocks, and it drops the type of the error
// with which the application refuses the switch height.
func (trial stagedTrial) orSwitch(err error) error {
	select {
	case <-trial.due:
		return sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}
	default:
		return err
	}
}

// waitForStop waits for SIGINT, SIGTERM or the switch to the flat store, which
// is a clean stop with an exit code of its own.
func (trial stagedTrial) waitForStop(failure <-chan error) error {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	select {
	case err := <-failure:
		return err
	case s := <-sigs:
		return sdkserver.ErrorCode{Code: int(s.(syscall.Signal)) + 128}
	case <-trial.due:
		return sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}
	}
}
