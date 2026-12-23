//go:build pebbledb

package server

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmcmd "github.com/NibiruChain/nibiru/v2/bft/cmd/nibiru-bft/commands"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/crypto/ed25519"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	"github.com/NibiruChain/nibiru/v2/bft/privval"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	sm "github.com/NibiruChain/nibiru/v2/bft/state"
	"github.com/NibiruChain/nibiru/v2/bft/store"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

const killChainID = "nibiru-localnet-0"

type memParams struct{ params *tmproto.ConsensusParams }

func (m *memParams) Get(sdk.Context) (*tmproto.ConsensusParams, error)  { return m.params, nil }
func (m *memParams) Has(sdk.Context) bool                               { return m.params != nil }
func (m *memParams) Set(_ sdk.Context, params *tmproto.ConsensusParams) { m.params = params }

// newChainApp is newFlatApp for a running node. Every block writes its height.
func newChainApp(logger log.Logger, db dbm.DB, _ io.Writer, _ types.AppOptions) types.Application {
	option, err := flatshadow.StoreOption(db, logger)
	if err != nil {
		panic(err)
	}
	a := flatApp{
		base: baseapp.NewBaseApp("flat", logger, dbm.NewMemDB(), nil, option, baseapp.SetChainID(killChainID)),
		key:  storetypes.NewKVStoreKey("a"),
	}
	a.base.MountStores(a.key)
	a.base.SetParamStore(&memParams{})
	a.base.SetInitChainer(func(_ sdk.Context, req abci.RequestInitChain) abci.ResponseInitChain {
		return abci.ResponseInitChain{Validators: req.Validators}
	})
	a.base.SetBeginBlocker(func(ctx sdk.Context, _ sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
		ctx.KVStore(a.key).Set([]byte("height"), []byte{byte(ctx.BlockHeight())})
		return sdk.ResponseBeginBlock{}
	})
	if err := a.base.LoadLatestVersion(); err != nil {
		panic(err)
	}
	return a
}

// signer is the node's own key file. It remembers every signature over all runs
// of a node, so it sees a second one that the key file should have refused.
type signer struct {
	*privval.FilePV
	mu      sync.Mutex
	signed  map[string]string // "height/round/step" -> signature
	twice   []string
	refused int
}

func (s *signer) record(height int64, round int32, step string, signature []byte, err error) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err != nil {
		s.refused++
		return err
	}
	at := fmt.Sprintf("%d/%d/%s", height, round, step)
	if old, ok := s.signed[at]; ok && old != string(signature) {
		s.twice = append(s.twice, at)
	}
	s.signed[at] = string(signature)
	return nil
}

func (s *signer) SignVote(chainID string, vote *tmproto.Vote) error {
	err := s.FilePV.SignVote(chainID, vote)
	return s.record(vote.Height, vote.Round, vote.Type.String(), vote.Signature, err)
}

func (s *signer) SignProposal(chainID string, proposal *tmproto.Proposal) error {
	err := s.FilePV.SignProposal(chainID, proposal)
	return s.record(proposal.Height, proposal.Round, "propose", proposal.Signature, err)
}

// stuck reports that the key file refused a proposal and a vote, or failed to.
func (s *signer) stuck() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refused >= 2 || len(s.twice) > 0
}

// loadSigner reads the key files as a start does. earlier may be nil.
func loadSigner(cfg *cmtcfg.Config, earlier *signer) *signer {
	s := &signer{
		FilePV: privval.LoadOrGenFilePV(cfg.PrivValidatorKeyFile(), cfg.PrivValidatorStateFile()),
		signed: map[string]string{},
	}
	if earlier != nil {
		for at, signature := range earlier.signed {
			s.signed[at] = signature
		}
	}
	return s
}

func killContext(root string) *sdkserver.Context {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	cfg := cmtcfg.TestConfig()
	cfg.SetRoot(root)
	cfg.DBBackend = string(dbm.PebbleDBBackend)
	cfg.P2P.ListenAddress = "tcp://127.0.0.1:0"
	cfg.RPC.ListenAddress, cfg.RPC.GRPCListenAddress = "", ""
	cfg.TxIndex.Indexer = "null"
	ctx.Config = cfg
	return ctx
}

// runNode starts the node on db, waits for done and stops it. The handshake,
// the write-ahead log and the voting are those of a real node.
func runNode(t *testing.T, ctx *sdkserver.Context, db dbm.DB, key *signer, done func(blocks int64) bool) {
	t.Helper()
	a := newChainApp(ctx.Logger, db, nil, nil).(flatApp)
	n, err := node.NewNode(
		ctx.Config, key, &p2p.NodeKey{PrivKey: ed25519.GenPrivKey()},
		proxy.NewLocalClientCreator(a.base.ABCIServer()),
		node.DefaultGenesisDocProviderFunc(ctx.Config), cmtcfg.DefaultDBProvider,
		node.DefaultMetricsProvider(ctx.Config.Instrumentation), ctx.Logger,
	)
	require.NoError(t, err)
	require.NoError(t, n.Start())
	require.Eventually(t, func() bool { return done(n.BlockStore().Height()) }, 20*time.Second, 5*time.Millisecond)
	require.NoError(t, n.Stop())
	closeStore, err := flatshadow.CloseStore(a)
	require.NoError(t, err)
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
}

// A rollback killed at any step leaves a node that starts again, runs the block
// that it still has to the same app hash, and goes on. It never signs a height,
// round and step in two ways: rollback leaves the signing state alone.
func TestStartAfterAKilledRollback(t *testing.T) {
	first := killContext(t.TempDir())
	data := first.Config.DBDir()
	for _, dir := range []string{data, filepath.Dir(first.Config.GenesisFile())} {
		require.NoError(t, os.MkdirAll(dir, 0o755))
	}
	key := loadSigner(first.Config, nil)
	pub, err := key.GetPubKey()
	require.NoError(t, err)
	require.NoError(t, (&cmttypes.GenesisDoc{
		ChainID: killChainID, GenesisTime: time.Now(),
		Validators: []cmttypes.GenesisValidator{{Address: pub.Address(), PubKey: pub, Power: 1}},
	}).SaveAs(first.Config.GenesisFile()))
	db, err := dbm.NewDB("flat", dbm.PebbleDBBackend, data)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(data, "flat-store.used"), nil, 0o600))
	runNode(t, first, db, key, func(blocks int64) bool { return blocks >= 4 })

	at := heights(t, first)
	n := at[0]
	require.Equal(t, [3]int64{n, n, n}, at)
	require.Contains(t, key.signed, fmt.Sprintf("%d/0/%s", n, tmproto.PrecommitType))
	var last cmttypes.BlockID
	var hash []byte
	consensus(t, first.Config, func(blocks *store.BlockStore, states sm.Store) {
		state, err := states.Load()
		require.NoError(t, err)
		last, hash = state.LastBlockID, state.AppHash
	})

	app := func(ctx *sdkserver.Context) error {
		return rollbackFlatApp(ctx, newChainApp, ctx.Config.DBDir(), n-1)
	}
	state := func(ctx *sdkserver.Context) error {
		_, _, err := tmcmd.RollbackState(ctx.Config, false)
		return err
	}
	command := func(ctx *sdkserver.Context) error {
		return rollbackFlat(ctx, newChainApp, ctx.Config.DBDir(), false)
	}
	hard := func(ctx *sdkserver.Context) error {
		return rollbackFlat(ctx, newChainApp, ctx.Config.DBDir(), true)
	}
	type steps []func(*sdkserver.Context) error
	for name, tc := range map[string]struct {
		steps steps
		want  [3]int64 // application, consensus state, last block
	}{
		"killed after the application":            {steps{app}, [3]int64{n - 1, n, n}},
		"killed there and run again":              {steps{app, command}, [3]int64{n - 1, n - 1, n}},
		"hard, killed before the block delete":    {steps{app, state}, [3]int64{n - 1, n - 1, n}},
		"after a block that the app had not run":  {steps{app, state, command}, [3]int64{n - 1, n - 1, n}},
		"after a block without a consensus state": {steps{state, command}, [3]int64{n - 1, n - 1, n}},
		"soft": {steps{command}, [3]int64{n - 1, n - 1, n}},
		"hard": {steps{hard}, [3]int64{n - 1, n - 1, n - 1}},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			require.NoError(t, os.CopyFS(root, os.DirFS(first.Config.RootDir)))
			ctx := killContext(root)
			signedBefore, err := os.ReadFile(ctx.Config.PrivValidatorStateFile())
			require.NoError(t, err)
			for _, step := range tc.steps {
				require.NoError(t, step(ctx))
			}
			require.Equal(t, tc.want, heights(t, ctx))
			signedAfter, err := os.ReadFile(ctx.Config.PrivValidatorStateFile())
			require.NoError(t, err)
			require.Equal(t, string(signedBefore), string(signedAfter))

			key := loadSigner(ctx.Config, key)
			db, err := flatshadow.OpenStore(ctx.Config.DBDir(), false, ctx.Logger)
			require.NoError(t, err)
			if tc.want[2] < n {
				// The node has voted for block n and no longer has it. It must
				// wait for the block from its peers. This node has none.
				runNode(t, ctx, db, key, func(int64) bool { return key.stuck() })
				require.Empty(t, key.twice)
				require.Equal(t, tc.want, heights(t, ctx))
				return
			}
			runNode(t, ctx, db, key, func(blocks int64) bool { return blocks > n })
			require.Empty(t, key.twice)
			got := heights(t, ctx)
			require.Greater(t, got[0], n)
			require.Equal(t, [3]int64{got[0], got[0], got[0]}, got)
			consensus(t, ctx.Config, func(blocks *store.BlockStore, _ sm.Store) {
				require.Equal(t, last, blocks.LoadBlockMeta(n).BlockID)
				require.Equal(t, hash, []byte(blocks.LoadBlockMeta(n+1).Header.AppHash))
			})
		})
	}
}
