package main

import (
	"errors"
	"fmt"
	"net"

	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

func statusCommand() *cobra.Command {
	cmd := rpc.StatusCommand()
	online := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		err := online(cmd, args)
		if err == nil || !localDialFailure(err) {
			return err
		}
		// Cosmovisor checks after exit, when BFT has saved U and the app is still at U-1.
		cfg := server.GetServerContextFromCmd(cmd).Config
		lock := config.BlockStoreOpenLock(cfg.DBDir())
		ok, err := lock.TryLock()
		if err != nil {
			return fmt.Errorf("open offline block store lock: %w", err)
		}
		if !ok {
			return errors.New("offline block store busy")
		}
		defer lock.Unlock()
		db, err := config.OpenDBReadOnly("blockstore", cfg)
		if err != nil {
			return fmt.Errorf("open offline block store: %w", err)
		}
		state, readErr := store.ReadBlockStoreState(db)
		if err := errors.Join(readErr, db.Close()); err != nil {
			return fmt.Errorf("read offline block store: %w", err)
		}
		if state.Base < 1 || state.Height < state.Base {
			return fmt.Errorf("invalid offline block store range %d..%d", state.Base, state.Height)
		}
		cmd.Printf(`{"offline":true,"SyncInfo":{"latest_block_height":"%d"}}`+"\n", state.Height)
		return nil
	}
	return cmd
}

// Check the address actually dialed, including when --node is a hostname.
func localDialFailure(err error) bool {
	var op *net.OpError
	if !errors.As(err, &op) || op.Op != "dial" {
		return false
	}
	switch addr := op.Addr.(type) {
	case *net.UnixAddr:
		return true
	case *net.TCPAddr:
		if addr.IP.IsLoopback() || addr.IP.IsUnspecified() {
			return true
		}
		local, err := net.InterfaceAddrs()
		if err != nil {
			return false
		}
		for _, a := range local {
			if network, ok := a.(*net.IPNet); ok && network.IP.Equal(addr.IP) {
				return true
			}
		}
	}
	return false
}
