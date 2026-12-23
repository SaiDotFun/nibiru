//go:build pebbledb

// Package apptest_test runs the full app on the height router. It is a package of
// its own because it needs libwasmvm, which the router's tests do not.
package apptest_test

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/router"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func openPebble(t *testing.T, dir, name string, readOnly bool) *dbm.PebbleDB {
	t.Helper()
	db, err := dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: readOnly})
	require.NoError(t, err)
	return db
}

func openNibiru(db dbm.DB, home string, options ...func(*baseapp.BaseApp)) *app.NibiruApp {
	options = append(options, baseapp.SetChainID(eth.EIP155ChainID_Testnet))
	return app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.AppOptionsMap{flags.FlagHome: home}, options...)
}

func appBlockHash(h int64) []byte { return binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h)) }

// appBlock runs the next block on a. work writes in it, as a transaction does.
func appBlock(t *testing.T, a *app.NibiruApp, start time.Time, work func(sdk.Context)) {
	t.Helper()
	h := a.LastBlockHeight() + 1
	header := tmproto.Header{
		ChainID: eth.EIP155ChainID_Testnet, Height: h,
		Time: start.Add(time.Duration(h) * time.Second), AppHash: a.LastCommitID().Hash,
	}
	_, err := a.ABCIServer().FinalizeBlock(context.Background(), &abci.RequestFinalizeBlock{
		Height: h, Time: header.Time, Hash: appBlockHash(h), Header: &header,
	})
	require.NoError(t, err)
	if work != nil {
		work(a.NewContext(false, header))
	}
	_, err = a.ABCIServer().Commit(context.Background(), &abci.RequestCommit{})
	require.NoError(t, err)
}

// TestOldHeightsOfTheApp asks a switched node for EVM traces, EVM calls and Wasm
// contract state at every height, through the gRPC routes. A copy of the node
// that stayed on IAVL must give the same bytes.
func TestOldHeightsOfTheApp(t *testing.T) {
	const deployAt, end = 2, 8
	dir, home := t.TempDir(), t.TempDir()
	start := time.Now().UTC()
	iavlDB := openPebble(t, dir, "application", false)
	node := openNibiru(iavlDB, home)
	gen := node.DefaultGenesis()
	gen[epochs.ModuleName] = node.AppCodec().MustMarshalJSON(epochs.DefaultGenesisFromTime(start))
	testapp.SetDefaultSudoGenesis(gen)
	gen, err := testapp.GenesisStateWithSingleValidator(node.AppCodec(), gen)
	require.NoError(t, err)
	state, err := json.Marshal(gen)
	require.NoError(t, err)
	node.InitChain(abci.RequestInitChain{
		ChainId: eth.EIP155ChainID_Testnet, Time: start,
		ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state,
	})

	// Every block after deployAt transfers 1000 tokens and increments a counter.
	var (
		deps      = evmtest.TestDeps{App: node, EvmKeeper: node.EvmKeeper, Sender: evmtest.NewEthPrivAcc()}
		recipient = gethcommon.BigToAddress(big.NewInt(69_420))
		token     gethcommon.Address
		counter   sdk.AccAddress
		creator   = sdk.AccAddress(make([]byte, 20))
		transfers = map[int64]*evm.MsgEthereumTx{}
		erc20     = embeds.SmartContract_TestERC20.ABI
	)
	contracts := wasmkeeper.NewGovPermissionKeeper(node.WasmKeeper)
	appBlock(t, node, start, nil)
	appBlock(t, node, start, func(ctx sdk.Context) {
		deps.SetCtx(ctx)
		deployed, err := evmtest.DeployContract(&deps, embeds.SmartContract_TestERC20)
		require.NoError(t, err)
		token = deployed.ContractAddr
		code, err := os.ReadFile("../../../../../../evm/precompile/test/hello_world_counter.wasm")
		require.NoError(t, err)
		id, _, err := contracts.Create(ctx, creator, code, nil)
		require.NoError(t, err)
		counter, _, err = contracts.Instantiate(ctx, id, creator, nil, []byte(`{"count": 0}`), "counter", nil)
		require.NoError(t, err)
	})
	for h := int64(deployAt + 1); h <= end; h++ {
		appBlock(t, node, start, func(ctx sdk.Context) {
			deps.SetCtx(ctx)
			input, err := erc20.Pack("transfer", recipient, big.NewInt(1000))
			require.NoError(t, err)
			nonce := node.EvmKeeper.GetAccNonce(ctx, deps.Sender.EthAddr)
			tx, signer, keys, err := evmtest.GenerateEthTxMsgAndSigner(evm.JsonTxArgs{
				From: &deps.Sender.EthAddr, To: &token,
				Nonce: (*hexutil.Uint64)(&nonce), Data: (*hexutil.Bytes)(&input),
			}, &deps, deps.Sender)
			require.NoError(t, err)
			require.NoError(t, tx.Sign(signer, keys))
			res, err := node.EvmKeeper.EthereumTx(ctx, tx)
			require.NoError(t, err)
			require.Empty(t, res.VmError)
			transfers[h] = tx
			_, err = contracts.Execute(ctx, counter, creator, []byte(`{"increment": {}}`), nil)
			require.NoError(t, err)
		})
	}

	flatDB := openPebble(t, dir, "flat", false)
	_, err = live.Import(context.Background(), iavlDB, flatDB, live.Options{Height: end})
	require.NoError(t, err)
	info, err := node.CommitMultiStore().GetCommitInfo(end)
	require.NoError(t, err)
	_, err = multi.Adopt(flatDB.DB(), end, info.Timestamp)
	require.NoError(t, err)
	require.NoError(t, iavlDB.Close())

	// Only one app may have a home's Wasm files open, so each gets a copy.
	copied := func(from string) string {
		to := filepath.Join(t.TempDir(), "copy")
		require.NoError(t, os.CopyFS(to, os.DirFS(from)))
		return to
	}
	stayedDB := openPebble(t, copied(dir), "application", false)
	stayed := openNibiru(stayedDB, copied(home))
	frozen := openPebble(t, dir, "application", true)
	routed, err := router.NewStore(multi.NewStore(flatDB.DB(), log.NewNopLogger()), flatDB.DB(), frozen, log.NewNopLogger())
	require.NoError(t, err)
	switched := openNibiru(flatDB, copied(home), func(a *baseapp.BaseApp) { a.SetCMS(routed) })
	for range 2 {
		appBlock(t, stayed, start, nil)
		appBlock(t, switched, start, nil)
	}

	type message interface{ Marshal() ([]byte, error) }
	ask := func(path string, height int64, req message) []byte {
		t.Helper()
		data, err := req.Marshal()
		require.NoError(t, err)
		query := abci.RequestQuery{Path: path, Data: data, Height: height}
		want, got := stayed.Query(query), switched.Query(query)
		require.Zero(t, want.Code, "%s at %d on IAVL: %s", path, height, want.Log)
		require.Zero(t, got.Code, "%s at %d: %s", path, height, got.Log)
		require.Equal(t, string(want.Value), string(got.Value), "%s at %d", path, height)
		return got.Value
	}
	balanceOf, err := erc20.Pack("balanceOf", recipient)
	require.NoError(t, err)
	callArgs, err := json.Marshal(evm.JsonTxArgs{To: &token, Input: (*hexutil.Bytes)(&balanceOf)})
	require.NoError(t, err)
	for h := int64(deployAt); h <= switched.LastBlockHeight(); h++ {
		done := min(h, end) - deployAt // transfers and increments so far

		var call evm.MsgEthereumTxResponse
		require.NoError(t, call.Unmarshal(ask("/eth.evm.v1.Query/EthCall", h,
			&evm.EthCallRequest{Args: callArgs, GasCap: 1_000_000})))
		require.Equal(t, 1000*done, new(big.Int).SetBytes(call.Ret).Int64(), "balance at %d", h)

		var count wasmtypes.QuerySmartContractStateResponse
		require.NoError(t, count.Unmarshal(ask("/cosmwasm.wasm.v1.Query/SmartContractState", h,
			&wasmtypes.QuerySmartContractStateRequest{Address: counter.String(), QueryData: []byte(`{"count": {}}`)})))
		require.Contains(t, string(count.Data), fmt.Sprintf(`"count":%d`, done), "counter at %d", h)

		// A node traces a transaction on the state before its block.
		tx := transfers[h+1]
		if tx == nil {
			continue
		}
		for _, tracer := range []string{"callTracer", "prestateTracer", ""} {
			trace := ask("/eth.evm.v1.Query/TraceTx", h, &evm.QueryTraceTxRequest{
				Msg: tx, BlockNumber: h + 1, BlockTime: start.Add(time.Duration(h+1) * time.Second),
				BlockHash: gethcommon.Bytes2Hex(appBlockHash(h + 1)), BlockMaxGas: -1,
				TraceConfig: &evm.TraceConfig{Tracer: tracer},
			})
			if tracer == "prestateTracer" && done > 0 {
				before := gethcommon.BigToHash(big.NewInt(1000 * done)).Hex()
				require.Contains(t, string(trace), before, "the trace at %d reads the recipient's old balance", h)
			}
		}
	}
	require.NoError(t, routed.Close())
}
