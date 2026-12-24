package app_test

import (
	"context"
	"encoding/json"
	"math/rand"
	"os"
	"path/filepath"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abcicli "github.com/NibiruChain/nibiru/v2/bft/abci/client"
	abciserver "github.com/NibiruChain/nibiru/v2/bft/abci/server"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cryptoenc "github.com/NibiruChain/nibiru/v2/bft/crypto/encoding"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestAppOverSocketMatchesInProcess runs the same blocks on two apps: one called
// in process, as `nibid start` does, and one behind an ABCI Unix socket, as in
// a node split into two processes. Every response and app hash must match.
func TestAppOverSocketMatchesInProcess(t *testing.T) {
	ctx := context.Background()
	chainID := eth.EIP155ChainID_Testnet
	key := secp256k1.GenPrivKey()
	sender := sdk.AccAddress(key.PubKey().Address())
	genesis := genesisWithAccount(t, sender, sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000_000_000))

	newApp := func() *app.NibiruApp {
		return app.NewNibiruApp(log.NewNopLogger(), tmdb.NewMemDB(), nil, true,
			sims.AppOptionsMap{flags.FlagHome: t.TempDir()}, baseapp.SetChainID(chainID))
	}
	local := newApp()

	// The path of a Unix socket has a short limit that t.TempDir can exceed.
	dir, err := os.MkdirTemp("", "abci")
	require.NoError(t, err)
	t.Cleanup(func() { os.RemoveAll(dir) })
	addr := "unix://" + filepath.Join(dir, "s")
	server := abciserver.NewSocketServer(addr, newApp().ABCIServer())
	require.NoError(t, server.Start())
	t.Cleanup(func() { _ = server.Stop() })

	clients := []abcicli.Client{
		abcicli.NewLocalClient(nil, local.ABCIServer()),
		abcicli.NewSocketClient(addr, true),
	}
	for _, client := range clients {
		require.NoError(t, client.Start())
		t.Cleanup(func() { _ = client.Stop() })
	}

	blockTime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	started := onBoth(t, clients, func(c abcicli.Client) (*abci.ResponseInitChain, error) {
		return c.InitChain(ctx, &abci.RequestInitChain{
			Time: blockTime, ChainId: chainID, InitialHeight: 1,
			ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: genesis,
		})
	})
	require.Len(t, started.Validators, 1)
	valKey, err := cryptoenc.PubKeyFromProto(started.Validators[0].PubKey)
	require.NoError(t, err)

	var height int64
	runBlock := func(txs ...[]byte) []*abci.ExecTxResult {
		height++
		blockTime = blockTime.Add(time.Second)
		proposal := onBoth(t, clients, func(c abcicli.Client) (*abci.ResponsePrepareProposal, error) {
			return c.PrepareProposal(ctx, &abci.RequestPrepareProposal{
				Height: height, Time: blockTime, Txs: txs, MaxTxBytes: 1_000_000,
				ProposerAddress: valKey.Address(),
			})
		})
		require.Equal(t, len(txs), len(proposal.Txs))
		processed := onBoth(t, clients, func(c abcicli.Client) (*abci.ResponseProcessProposal, error) {
			return c.ProcessProposal(ctx, &abci.RequestProcessProposal{
				Height: height, Time: blockTime, Txs: proposal.Txs, ProposerAddress: valKey.Address(),
			})
		})
		require.True(t, processed.IsAccepted())
		block := onBoth(t, clients, func(c abcicli.Client) (*abci.ResponseFinalizeBlock, error) {
			return c.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{
				Height: height, Time: blockTime, Txs: proposal.Txs,
				ProposerAddress: valKey.Address(),
			})
		})
		onBoth(t, clients, func(c abcicli.Client) (*abci.ResponseCommit, error) {
			return c.Commit(ctx, &abci.RequestCommit{})
		})
		info := onBoth(t, clients, func(c abcicli.Client) (*abci.ResponseInfo, error) {
			return c.Info(ctx, &abci.RequestInfo{})
		})
		require.Equal(t, height, info.LastBlockHeight)
		require.Equal(t, block.AppHash, info.LastBlockAppHash)
		return block.TxResults
	}
	runBlock()

	account := local.AccountKeeper.GetAccount(local.NewContext(true, tmproto.Header{Height: height}), sender)
	require.NotNil(t, account)
	sequence := account.GetSequence()
	signTx := func(msg sdk.Msg) []byte {
		tx, err := sims.GenSignedMockTx(rand.New(rand.NewSource(int64(sequence))), local.GetTxConfig(),
			[]sdk.Msg{msg}, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000)),
			sims.DefaultGenTxGas, chainID,
			[]uint64{account.GetAccountNumber()}, []uint64{sequence}, key)
		require.NoError(t, err)
		sequence++
		txBytes, err := local.GetTxConfig().TxEncoder()(tx)
		require.NoError(t, err)
		return txBytes
	}
	send := func(amount int64) sdk.Msg {
		return banktypes.NewMsgSend(sender, sdk.AccAddress("recipient___________"),
			sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, amount)))
	}

	results := runBlock(
		signTx(send(5)),
		signTx(send(9_000_000_000_000)), // more than the balance
		signTx(&wasmtypes.MsgStoreCode{Sender: sender.String(), WASMByteCode: wasmtestdata.HackatomContractWasm}),
	)
	require.True(t, results[0].IsOK(), results[0].Log)
	require.False(t, results[1].IsOK())
	require.True(t, results[2].IsOK(), results[2].Log)

	initMsg, err := json.Marshal(map[string]string{"verifier": sender.String(), "beneficiary": sender.String()})
	require.NoError(t, err)
	results = runBlock(signTx(&wasmtypes.MsgInstantiateContract{
		Sender: sender.String(), CodeID: lastCodeID(local, height), Label: "socket", Msg: initMsg,
	}))
	require.True(t, results[0].IsOK(), results[0].Log)
	runBlock()
}

// onBoth makes the same call on every client, requires equal responses, and
// returns the response.
func onBoth[R proto.Message](t *testing.T, clients []abcicli.Client, call func(abcicli.Client) (R, error)) R {
	t.Helper()
	first, err := call(clients[0])
	require.NoError(t, err)
	for _, client := range clients[1:] {
		other, err := call(client)
		require.NoError(t, err)
		require.Equal(t, proto.MarshalTextString(first), proto.MarshalTextString(other))
	}
	return first
}

func lastCodeID(chain *app.NibiruApp, height int64) (last uint64) {
	chain.WasmKeeper.IterateCodeInfos(chain.NewContext(true, tmproto.Header{Height: height}), func(id uint64, _ wasmtypes.CodeInfo) bool {
		last = id
		return false
	})
	return last
}

// genesisWithAccount returns the test app's genesis with one more account.
func genesisWithAccount(t *testing.T, addr sdk.AccAddress, coin sdk.Coin) []byte {
	t.Helper()
	chain, gen := testapp.NewNibiruTestApp(app.GenesisState{})
	cdc := chain.AppCodec()

	var auth authtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[authtypes.ModuleName], &auth)
	accounts, err := authtypes.UnpackAccounts(auth.Accounts)
	require.NoError(t, err)
	gen[authtypes.ModuleName] = cdc.MustMarshalJSON(authtypes.NewGenesisState(
		auth.Params, append(accounts, authtypes.NewBaseAccountWithAddress(addr))))

	var bank banktypes.GenesisState
	cdc.MustUnmarshalJSON(gen[banktypes.ModuleName], &bank)
	bank.Balances = append(bank.Balances, banktypes.Balance{Address: addr.String(), Coins: sdk.NewCoins(coin)})
	bank.Supply = bank.Supply.Add(coin)
	gen[banktypes.ModuleName] = cdc.MustMarshalJSON(&bank)

	bz, err := json.Marshal(gen)
	require.NoError(t, err)
	return bz
}
