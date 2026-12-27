package app_test

import (
	"errors"
	"math/rand"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
)

// The disk of one node fails its reads during one part of a block. The node must
// refuse the block, keep its last height, and get the same app hash as a healthy
// node when it runs the block again on a repaired disk.
func TestFailedReadRefusesBlock(t *testing.T) {
	chainID := eth.EIP155ChainID_Testnet
	key := secp256k1.GenPrivKey()
	sender := sdk.AccAddress(key.PubKey().Address())
	genesis := genesisWithAccount(t, sender, sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000_000_000))
	start := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

	var broken atomic.Bool
	var failed atomic.Int64
	disk := vfs.NewMem()
	fs := errorfs.Wrap(disk, errorfs.InjectorFunc(func(op errorfs.Op, _ string) error {
		if broken.Load() && op.OpKind() == errorfs.OpKindRead {
			failed.Add(1)
			return errors.New("input/output error")
		}
		return nil
	}))
	home := t.TempDir()
	// open starts a node whose disk fails in the given part of block 3.
	open := func(fs vfs.FS, part string) (*app.NibiruApp, func()) {
		cache := pebble.NewCache(1) // so that reads reach the files
		db, err := pebble.Open("flat.db", &pebble.Options{FS: fs, Cache: cache})
		cache.Unref()
		require.NoError(t, err)
		store := multi.NewStore(db, log.NewNopLogger())
		node := app.NewNibiruApp(log.NewNopLogger(), tmdb.NewMemDB(), nil, false,
			sims.AppOptionsMap{flags.FlagHome: home}, baseapp.SetChainID(chainID),
			func(b *baseapp.BaseApp) { b.SetCMS(store) })
		node.SetBeginBlocker(func(ctx sdk.Context, req sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
			broken.Store(part == "begin")
			res := node.BeginBlocker(ctx, req)
			broken.Store(part == "transaction")
			return res
		})
		node.SetEndBlocker(func(ctx sdk.Context, req sdk.RequestEndBlock) (res sdk.ResponseEndBlock) {
			broken.Store(part == "end" || part == "recovered end")
			defer func() { broken.Store(part == "hash") }()
			if part == "recovered end" { // as in x/consensus
				defer func() { _ = recover() }()
			}
			return node.EndBlocker(ctx, req)
		})
		require.NoError(t, node.LoadLatestVersion())
		return node, func() {
			broken.Store(false)
			require.NoError(t, store.Close())
			require.NoError(t, db.Flush())
			// A panic inside a loop leaves its iterator open.
			if err := db.Close(); part == "" {
				require.NoError(t, err)
			}
		}
	}
	finalize := func(node *app.NibiruApp, height int64, txs ...[]byte) (*abci.ResponseFinalizeBlock, error) {
		return node.ABCIServer().FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{
			Height: height, Time: start.Add(time.Duration(height) * time.Second), Txs: txs,
		})
	}

	node, stop := open(fs, "")
	_, err := node.ABCIServer().InitChain(t.Context(), &abci.RequestInitChain{
		Time: start, ChainId: chainID, InitialHeight: 1,
		ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: genesis,
	})
	require.NoError(t, err)
	for height := int64(1); height <= 2; height++ {
		_, err := finalize(node, height)
		require.NoError(t, err)
		_, err = node.ABCIServer().Commit(t.Context(), &abci.RequestCommit{})
		require.NoError(t, err)
	}
	account := node.AccountKeeper.GetAccount(node.NewContext(true, tmproto.Header{Height: 2}), sender)
	sign := func(sequence, gas uint64) []byte {
		tx, err := sims.GenSignedMockTx(rand.New(rand.NewSource(1)), node.GetTxConfig(),
			[]sdk.Msg{banktypes.NewMsgSend(sender, sdk.AccAddress("recipient___________"),
				sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 5)))},
			sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000)), gas, chainID,
			[]uint64{account.GetAccountNumber()}, []uint64{sequence}, key)
		require.NoError(t, err)
		bz, err := node.GetTxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		return bz
	}
	// The second transaction runs out of gas, which is a normal result.
	txs := [][]byte{
		sign(account.GetSequence(), sims.DefaultGenTxGas),
		sign(account.GetSequence()+1, 60_000),
	}
	stop()

	var want *abci.ResponseFinalizeBlock
	// Every part starts from block 2, because nothing below commits block 3.
	for _, part := range []string{"", "begin", "transaction", "end", "recovered end", "hash"} {
		t.Run("fault in "+part, func(t *testing.T) {
			failed.Store(0)
			node, stop := open(fs, part)
			var stopped error
			node.SetMachineFailureHandler(func(err error) { stopped = err })
			res, err := finalize(node, 3, txs...)
			if part == "" {
				require.NoError(t, err)
				require.NoError(t, stopped)
				require.True(t, res.TxResults[0].IsOK(), res.TxResults[0].Log)
				require.EqualValues(t, 11, res.TxResults[1].Code, res.TxResults[1].Log)
				want = res
				stop()
				return
			}
			var restart baseapp.RestartError
			require.ErrorAs(t, err, &restart)
			require.EqualValues(t, 3, restart.Height)
			require.ErrorContains(t, err, "input/output error")
			require.Equal(t, err, stopped)
			require.Nil(t, res)
			require.Positive(t, failed.Load())
			if part == "recovered end" { // nothing reached the working state
				require.Equal(t, node.LastCommitID().Hash, node.CommitMultiStore().(interface{ WorkingHash() []byte }).WorkingHash())
			}
			stop()

			node, stop = open(disk, "")
			defer stop()
			require.EqualValues(t, 2, node.LastBlockHeight())
			res, err = finalize(node, 3, txs...)
			require.NoError(t, err)
			require.Equal(t, want, res)
		})
	}
}
