//go:build !nibiru_flat_staged

package server

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"

	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
)

// An ordinary build has no staged trials: see flat_staged.go.

func stagedCommands() []*cobra.Command { return nil }

func addFlatFlags(*cobra.Command) {}

func checkFlatChain(*sdkserver.Context, bool) error { return nil }

func chooseStaged(context.Context, *sdkserver.Context, bool, string, func() (dbm.DB, error)) (bool, error) {
	return false, nil
}

func stagedOldHeights(dbm.DB, string) (dbm.DB, bool, error) { return nil, false, nil }

func stagedExit(*cobra.Command, sdkserver.ErrorCode) error { return nil }

type stagedTrial struct{}

func newStagedTrial() stagedTrial { return stagedTrial{} }

func (stagedTrial) start(*sdkserver.Context, types.Application, dbm.DB, string) (func(), error) {
	return func() {}, nil
}

func (stagedTrial) orSwitch(err error) error { return err }

func (stagedTrial) waitForStop(failure <-chan error) error {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	select {
	case err := <-failure:
		return err
	case s := <-sigs:
		return sdkserver.ErrorCode{Code: int(s.(syscall.Signal)) + 128}
	}
}
