// Command localnet has the parts of a network of four validators, two of them
// Go nodes, that a test starts and kills one by one:
//
//	localnet init DIR P2P... RPC... LINK...  writes the homes DIR/0 to DIR/3
//	localnet node HOME                       runs a Go validator
//	localnet app HOME                        runs the application of a Rust one
//
// Nodes 0 and 2 are for Go. LINK is an address for each pair of nodes, in the
// order 0-1, 0-2, 0-3, 1-2, 1-3, 2-3. The first node of a pair dials it, and
// the test forwards it to the second one.
//
// The last two stop when standard input closes.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/spf13/viper"

	"github.com/NibiruChain/nibiru/v2/bft/abci/example/kvstore"
	"github.com/NibiruChain/nibiru/v2/bft/abci/server"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cfg "github.com/NibiruChain/nibiru/v2/bft/config"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/mempool"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	validators = 4
	links      = validators * (validators - 1) / 2
)

func main() {
	err := errors.New("usage: localnet init DIR P2P... RPC... LINK... | node HOME | app HOME")
	if args := os.Args[1:]; len(args) == 2+2*validators+links && args[0] == "init" {
		err = initHomes(args[1], args[2:])
	} else if len(args) == 2 && args[0] == "node" {
		err = runNode(args[1])
	} else if len(args) == 2 && args[0] == "app" {
		err = runApp(args[1])
	}
	if err != nil {
		log.Fatal(err)
	}
}

func initHomes(dir string, addrs []string) error {
	p2pAddrs, addrs := addrs[:validators], addrs[validators:]
	rpcAddrs, linkAddrs := addrs[:validators], addrs[validators:]
	genesis := &types.GenesisDoc{
		ChainID:         "bft-faults",
		GenesisTime:     time.Now().UTC(),
		InitialHeight:   1,
		ConsensusParams: types.DefaultConsensusParams(),
	}
	// Small enough for debug builds on a busy machine.
	genesis.ConsensusParams.Block.MaxBytes = 1 << 20
	configs := make([]*cfg.Config, validators)
	ids := make([]p2p.ID, validators)
	for i := range configs {
		config := cfg.DefaultConfig()
		config.SetRoot(filepath.Join(dir, fmt.Sprint(i)))
		cfg.EnsureRoot(config.RootDir)
		config.P2P.ListenAddress = "tcp://" + p2pAddrs[i]
		config.P2P.AllowDuplicateIP = true
		config.P2P.AddrBookStrict = false
		config.P2P.PexReactor = false
		config.TxIndex.Indexer = "null"
		config.Consensus.TimeoutCommit = 200 * time.Millisecond
		if i%2 == 0 {
			config.ProxyApp = "persistent_kvstore"
			config.RPC.ListenAddress = "tcp://" + rpcAddrs[i]
		} else {
			config.ProxyApp = "unix://" + filepath.Join(config.RootDir, "app.sock")
			config.RPC.ListenAddress = ""
		}
		nodeKey, err := p2p.LoadOrGenNodeKey(config.NodeKeyFile())
		if err != nil {
			return err
		}
		ids[i] = nodeKey.ID()
		signer := privval.LoadOrGenFilePV(config.PrivValidatorKeyFile(), config.PrivValidatorStateFile())
		genesis.Validators = append(genesis.Validators, types.GenesisValidator{
			PubKey: signer.Key.PubKey, Power: 10, Name: fmt.Sprint(i),
		})
		configs[i] = config
	}
	if err := genesis.ValidateAndComplete(); err != nil {
		return err
	}
	for i, config := range configs {
		var peers []string
		for j := i + 1; j < validators; j++ {
			peers = append(peers, p2p.IDAddressString(ids[j], linkAddrs[0]))
			linkAddrs = linkAddrs[1:]
		}
		config.P2P.PersistentPeers = strings.Join(peers, ",")
		cfg.WriteConfigFile(filepath.Join(config.RootDir, "config", "config.toml"), config)
		if err := genesis.SaveAs(config.GenesisFile()); err != nil {
			return err
		}
	}
	return nil
}

func runNode(home string) error {
	config := cfg.DefaultConfig()
	v := viper.New()
	v.SetConfigFile(filepath.Join(home, "config", "config.toml"))
	if err := v.ReadInConfig(); err != nil {
		return err
	}
	if err := v.Unmarshal(config); err != nil {
		return err
	}
	config.SetRoot(home)
	logger := cmtlog.NewFilter(cmtlog.NewTMLogger(os.Stderr), cmtlog.AllowInfo())
	n, err := node.DefaultNewNode(config, logger)
	if err != nil {
		return err
	}
	if err := n.Start(); err != nil {
		return err
	}
	go func() {
		// Blocks of one and of several parts.
		for i := 0; ; i++ {
			time.Sleep(300 * time.Millisecond)
			tx := fmt.Sprintf("%d=%s", time.Now().UnixNano(), strings.Repeat("x", i%4*40_000+1))
			// Fails while the pool is full, for example without a quorum.
			_ = n.Mempool().CheckTx(types.Tx(tx), nil, mempool.TxInfo{})
		}
	}()
	return waitForParent()
}

// committedApp survives a kill of its node. The kvstore reports a block as done
// once it has run, so this one forgets a block that was not committed.
type committedApp struct {
	*kvstore.Application
	db   dbm.DB
	open bool
}

func (a *committedApp) Info(ctx context.Context, req *abci.RequestInfo) (*abci.ResponseInfo, error) {
	if a.open {
		a.Application, a.open = kvstore.NewApplication(a.db), false
	}
	return a.Application.Info(ctx, req)
}

func (a *committedApp) FinalizeBlock(ctx context.Context, req *abci.RequestFinalizeBlock) (*abci.ResponseFinalizeBlock, error) {
	a.open = true
	return a.Application.FinalizeBlock(ctx, req)
}

func (a *committedApp) Commit(ctx context.Context, req *abci.RequestCommit) (*abci.ResponseCommit, error) {
	a.open = false
	return a.Application.Commit(ctx, req)
}

func runApp(home string) error {
	db := dbm.NewMemDB()
	kv := &committedApp{Application: kvstore.NewApplication(db), db: db}
	app := server.NewSocketServer("unix://"+filepath.Join(home, "app.sock"), kv)
	if err := app.Start(); err != nil {
		return err
	}
	return waitForParent()
}

func waitForParent() error {
	_, err := io.Copy(io.Discard, os.Stdin)
	return err
}
