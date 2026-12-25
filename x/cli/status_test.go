//go:build pebbledb

package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/require"

	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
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
			cfg := cmtcfg.DefaultConfig().SetRoot(home)
			cfg.DBBackend, cfg.DBPath = string(engine), "custom"
			dir := cfg.DBDir()
			out, err := cliCommand("init", "test", "--chain-id=nibiru-localnet-0", "--home", home).CombinedOutput()
			require.NoError(t, err, "%s", out)
			cmtcfg.WriteConfigFile(filepath.Join(home, "config", "config.toml"), cfg)
			require.NoError(t, os.WriteFile(filepath.Join(home, "config", "client.toml"), []byte("node = \"tcp://localhost:0\"\n"), 0600))
			run := func(args ...string) ([]byte, error) {
				cmd := cliCommand(append([]string{"status", "--home", home}, args...)...)
				cmd.Env = []string{
					envRunCLI + "=1", "HOME=" + home, "TMPDIR=" + home,
					"GOCOVERDIR=" + t.TempDir(), "LD_LIBRARY_PATH=" + os.Getenv("LD_LIBRARY_PATH"),
				}
				return cmd.CombinedOutput()
			}
			wantError := func(text string, args ...string) {
				t.Helper()
				out, err := run(args...)
				require.Error(t, err)
				require.Contains(t, string(out), text)
				require.NotContains(t, string(out), "panic:")
			}
			out, err = run("--help")
			require.NoError(t, err)
			require.Contains(t, string(out), "offline set to true and exits 0")
			wantError("open offline block store")
			require.NoDirExists(t, dir)
			path := filepath.Join(dir, "blockstore.db")
			require.NoError(t, os.MkdirAll(path, 0700))
			wantError("LOCK")
			entries, err := os.ReadDir(path)
			require.NoError(t, err)
			require.Empty(t, entries)

			db, err := dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			store.SaveBlockStoreState(&cmtstore.BlockStoreState{Base: 1, Height: 143}, db)
			wantError("open offline block store")
			require.NoError(t, db.Close())

			out, err = run()
			require.NoError(t, err, "%s", out)
			require.JSONEq(t, `{"offline":true,"SyncInfo":{"latest_block_height":"143"}}`, string(out))
			wantError("connection refused", "--node", "tcp://localhost:0")
			t.Run("restart", func(t *testing.T) { testStatusDuringRestart(t, cfg) })
			lock := filepath.Join(path, "LOCK")
			require.NoError(t, os.Remove(lock))
			wantError("LOCK")
			require.NoFileExists(t, lock)

			db, err = dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			require.NoError(t, db.SetSync([]byte("blockStore"), []byte{0xff}))
			require.NoError(t, db.Close())
			wantError("read offline block store")

			db, err = dbm.NewDB("blockstore", engine, dir)
			require.NoError(t, err)
			require.NoError(t, db.DeleteSync([]byte("blockStore")))
			require.NoError(t, db.Close())
			wantError("invalid offline block store range")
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

func testStatusDuringRestart(t *testing.T, cfg *cmtcfg.Config) {
	reader, err := cmtcfg.OpenDBReadOnly("blockstore", cfg)
	require.NoError(t, err)
	closeReader := sync.OnceFunc(func() { require.NoError(t, reader.Close()) })
	defer closeReader()
	cmd := cliCommand("start", "--home", cfg.RootDir)
	pipe, err := cmd.StdoutPipe()
	require.NoError(t, err)
	cmd.Stderr = cmd.Stdout
	require.NoError(t, cmd.Start())
	timer := time.AfterFunc(15*time.Second, func() { _ = cmd.Process.Kill() })
	defer timer.Stop()
	lines := bufio.NewScanner(pipe)
	var log bytes.Buffer
	for lines.Scan() {
		log.Write(lines.Bytes())
		if bytes.Contains(lines.Bytes(), []byte("retrying block store open")) {
			// Let startup check the database directories before planting the state error.
			require.NoError(t, os.WriteFile(filepath.Join(cfg.DBDir(), "state.db"), nil, 0600))
			closeReader()
		}
	}
	require.NoError(t, lines.Err())
	require.Error(t, cmd.Wait())
	require.Contains(t, log.String(), "retrying block store open")
	require.Contains(t, log.String(), "state.db")
}
