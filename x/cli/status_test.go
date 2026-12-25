//go:build pebbledb

package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	cmtstore "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/store"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	cryptocodec "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/codec"
)

// Cosmovisor parses stdout and stderr together after the old binary exits.
func TestStatusOffline(t *testing.T) {
	for _, engine := range []dbm.BackendType{dbm.GoLevelDBBackend, dbm.PebbleDBBackend} {
		t.Run(string(engine), func(t *testing.T) {
			home := t.TempDir()
			dir := filepath.Join(home, "custom")
			config := filepath.Join(home, "config")
			require.NoError(t, os.Mkdir(config, 0700))
			toml := fmt.Sprintf("db_backend = %q\ndb_dir = \"custom\"\n", engine)
			require.NoError(t, os.WriteFile(filepath.Join(config, "config.toml"), []byte(toml), 0600))
			require.NoError(t, os.WriteFile(filepath.Join(config, "client.toml"), []byte("node = \"tcp://localhost:0\"\n"), 0600))
			run := func() ([]byte, error) {
				cmd := cliCommand("status", "--home", home)
				cmd.Env = []string{envRunCLI + "=1", "HOME=" + home, "TMPDIR=" + home, "LD_LIBRARY_PATH=" + os.Getenv("LD_LIBRARY_PATH")}
				return cmd.CombinedOutput()
			}
			out, err := run()
			require.Error(t, err)
			require.Contains(t, string(out), "open offline block store")
			require.NoDirExists(t, dir)

			db, err := dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			store.SaveBlockStoreState(&cmtstore.BlockStoreState{Base: 1, Height: 143}, db)
			out, err = run()
			require.Error(t, err, "writer holds the store")
			require.Contains(t, string(out), "open offline block store")
			require.NoError(t, db.Close())

			out, err = run()
			require.NoError(t, err, "%s", out)
			require.JSONEq(t, `{"offline":true,"SyncInfo":{"latest_block_height":"143"}}`, string(out))

			db, err = dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			require.NoError(t, db.SetSync([]byte("blockStore"), []byte{0xff}))
			require.NoError(t, db.Close())
			out, err = run()
			require.Error(t, err)
			require.Contains(t, string(out), "read offline block store")
			require.NotContains(t, string(out), "panic:")

			db, err = dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			require.NoError(t, db.DeleteSync([]byte("blockStore")))
			require.NoError(t, db.Close())
			out, err = run()
			require.Error(t, err)
			require.Contains(t, string(out), "invalid offline block store range")
		})
	}
}

type statusClient struct {
	client.TendermintRPC
	err error
}

func (c statusClient) Status(context.Context) (*coretypes.ResultStatus, error) {
	return &coretypes.ResultStatus{SyncInfo: coretypes.SyncInfo{LatestBlockHeight: 142}}, c.err
}

func TestStatusRPC(t *testing.T) {
	amino := codec.NewLegacyAmino()
	cryptocodec.RegisterCrypto(amino)
	run := func(cmd *cobra.Command, rpcErr error) (string, error) {
		var out bytes.Buffer
		cmd.SetOut(&out)
		ctx := client.Context{}.WithClient(statusClient{err: rpcErr}).WithLegacyAmino(amino)
		cmd.SetContext(context.WithValue(context.Background(), client.ClientContextKey, &ctx))
		err := cmd.RunE(cmd, nil)
		return out.String(), err
	}
	want, err := run(rpc.StatusCommand(), nil)
	require.NoError(t, err)
	require.Contains(t, want, `"latest_block_height":"142"`)
	got, err := run(statusCommand(), nil)
	require.NoError(t, err)
	require.Equal(t, want, got)

	remote := &net.OpError{Op: "dial", Net: "tcp", Addr: &net.TCPAddr{IP: net.ParseIP("192.0.2.1")}, Err: errors.New("connection refused")}
	for _, rpcErr := range []error{remote, errors.New("RPC rejected request")} {
		got, err := run(statusCommand(), rpcErr)
		require.Same(t, rpcErr, err)
		require.Empty(t, got)
	}
}

func TestStatusDuringRestart(t *testing.T) {
	for _, engine := range []string{"goleveldb", "pebbledb"} {
		t.Run(engine, func(t *testing.T) {
			home := t.TempDir()
			cfg := config.DefaultConfig().SetRoot(home)
			cfg.DBBackend = engine
			out, err := cliCommand("init", "test", "--chain-id=nibiru-localnet-0", "--home", home).CombinedOutput()
			require.NoError(t, err, "%s", out)
			config.WriteConfigFile(filepath.Join(home, "config", "config.toml"), cfg)
			db, err := dbm.NewDB("blockstore", dbm.BackendType(engine), cfg.DBDir())
			require.NoError(t, err)
			store.SaveBlockStoreState(&cmtstore.BlockStoreState{Base: 1, Height: 143}, db)
			require.NoError(t, db.Close())
			// BFT opens state immediately after blockstore. Stop there, before genesis.
			require.NoError(t, os.WriteFile(filepath.Join(cfg.DBDir(), "state.db"), nil, 0600))
			out, err = cliCommand("start", "--home", home).CombinedOutput()
			require.Error(t, err)
			require.Contains(t, string(out), "state.db")

			cmd := cliCommand("start", "--home", home)
			var log bytes.Buffer
			cmd.Stdout, cmd.Stderr = &log, &log
			// Pause a status reader at the point where it owns both locks.
			func() {
				lock, err := config.LockBlockStoreDir(cfg.DBDir(), false)
				require.NoError(t, err)
				defer lock.Close()
				reader, err := config.OpenDBReadOnly("blockstore", cfg)
				require.NoError(t, err)
				defer reader.Close()
				require.NoError(t, cmd.Start())
				t.Cleanup(func() {
					if cmd.ProcessState == nil {
						_ = cmd.Process.Kill()
						_ = cmd.Wait()
					}
				})
				for range 4 {
					out, err := cliCommand("status", "--home", home, "--node", "tcp://localhost:0").CombinedOutput()
					require.Error(t, err)
					require.Contains(t, string(out), "open offline block store lock")
				}
			}()
			require.Error(t, cmd.Wait())
			require.Contains(t, log.String(), "state.db")
		})
	}
}
