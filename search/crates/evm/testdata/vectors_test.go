// Writes go_vectors.json: transactions the recorded mainnet blocks lack, and
// what the Go indexer and signer make of them. To run it, copy this file to
// evm/indexer and run
//
//	VECTORS=out.json go test ./evm/indexer -run TestWriteVectors
package indexer_test

import (
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/indexer"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
)

func TestWriteVectors(t *testing.T) {
	key, err := crypto.ToECDSA(crypto.Keccak256([]byte("search vectors")))
	require.NoError(t, err)
	chainID := big.NewInt(6900)
	to := common.HexToAddress("0x00000000000000000000000000000000000000AA")
	wide, _ := new(big.Int).SetString("123456789012345678901234567890", 10)
	access := gethcore.AccessList{
		{Address: to, StorageKeys: []common.Hash{{1}, {31: 2}}},
		{Address: common.Address{9}},
	}
	sign := func(signer gethcore.Signer, data gethcore.TxData) *evm.MsgEthereumTx {
		msg := new(evm.MsgEthereumTx)
		require.NoError(t, msg.FromEthereumTx(gethcore.MustSignNewTx(key, signer, data)))
		return msg
	}
	latest := gethcore.LatestSignerForChainID(chainID)
	transfer := func(nonce uint64) *evm.MsgEthereumTx {
		return sign(latest, &gethcore.LegacyTx{Nonce: nonce, GasPrice: big.NewInt(7), Gas: 21_000, To: &to, Value: big.NewInt(1)})
	}

	enc := app.MakeEncodingConfig()
	clientCtx := client.Context{}.WithTxConfig(enc.TxConfig).WithCodec(enc.Codec)
	encode := func(msgs ...*evm.MsgEthereumTx) []byte {
		b := enc.TxConfig.NewTxBuilder()
		option, err := codectypes.NewAnyWithValue(new(evm.ExtensionOptionsEthereumTx))
		require.NoError(t, err)
		b.(authtx.ExtensionOptionsTxBuilder).SetExtensionOptions(option)
		var all []sdk.Msg
		for _, m := range msgs {
			all = append(all, m)
		}
		require.NoError(t, b.SetMsgs(all...))
		bz, err := enc.TxConfig.TxEncoder()(b.GetTx())
		require.NoError(t, err)
		return bz
	}
	pending := func(m *evm.MsgEthereumTx, index int) abci.Event {
		return abci.Event{Type: evm.PendingEthereumTxEvent, Attributes: []abci.EventAttribute{
			{Key: "eth_hash", Value: m.Hash}, {Key: "index", Value: fmt.Sprint(index)},
		}}
	}
	done := func(m *evm.MsgEthereumTx, index, gas int, vmError string) abci.Event {
		e, err := sdk.TypedEventToEvent(&evm.EventEthereumTx{
			EthHash: m.Hash, Index: fmt.Sprint(index), GasUsed: fmt.Sprint(gas), VmError: vmError,
		})
		require.NoError(t, err)
		return abci.Event(e)
	}

	m := []*evm.MsgEthereumTx{
		sign(latest, &gethcore.AccessListTx{ChainID: chainID, Nonce: 300, GasPrice: wide, Gas: 90_000, To: &to, Value: wide, Data: make([]byte, 60), AccessList: access}),
		// A contract creation that reverts, signed without replay protection.
		sign(gethcore.HomesteadSigner{}, &gethcore.LegacyTx{Nonce: 0, GasPrice: big.NewInt(0), Gas: 80_000, Value: big.NewInt(0), Data: []byte{0x60}}),
		// Two messages in one transaction.
		sign(latest, &gethcore.DynamicFeeTx{ChainID: chainID, Nonce: 128, GasTipCap: big.NewInt(1), GasFeeCap: wide, Gas: 70_000, Value: big.NewInt(256), Data: []byte{0x80}, AccessList: access}),
		transfer(2),
		transfer(3), // exceeds the block gas limit
		transfer(4), // fails for another reason
		transfer(5), // has no events
		transfer(6), // has only the pending event
		// Signed for another chain.
		sign(gethcore.LatestSignerForChainID(big.NewInt(1)), &gethcore.LegacyTx{Nonce: 7, GasPrice: big.NewInt(1), Gas: 21_000, To: &to, Value: big.NewInt(1)}),
	}
	txs := []cmttypes.Tx{encode(m[0]), encode(m[1]), encode(m[2], m[3]), encode(m[4]), encode(m[5]), encode(m[6]), encode(m[7]), encode(m[8])}
	results := []*abci.ExecTxResult{
		{GasUsed: 30_000, Events: []abci.Event{pending(m[0], 0), done(m[0], 0, 30_000, "")}},
		{GasUsed: 80_000, Events: []abci.Event{pending(m[1], 1), done(m[1], 1, 80_000, "execution reverted")}},
		{GasUsed: 75_000, Events: []abci.Event{pending(m[2], 2), pending(m[3], 3), done(m[2], 2, 54_000, ""), done(m[3], 3, 21_000, "")}},
		{Code: 11, GasUsed: 21_000, Log: "out of gas in location: block gas meter; gasWanted: 21000", Events: []abci.Event{pending(m[4], 4)}},
		{Code: 5, GasUsed: 100, Log: "nonce mismatch"},
		{GasUsed: 200},
		{GasUsed: 300, Events: []abci.Event{pending(m[7], 5)}},
		{GasUsed: 21_000, Events: []abci.Event{pending(m[8], 6), done(m[8], 6, 21_000, "")}},
	}

	idx := indexer.NewEVMTxIndexer(dbm.NewMemDB(), tmlog.NewNopLogger(), clientCtx)
	require.NoError(t, idx.IndexBlock(
		&cmttypes.Block{Header: cmttypes.Header{Height: 5}, Data: cmttypes.Data{Txs: txs}}, results))

	type vector struct {
		Bytes  []byte           `json:"bytes"`
		Code   uint32           `json:"code"`
		Log    string           `json:"log"`
		Gas    string           `json:"gas_used"`
		Events []map[string]any `json:"events"`
	}
	var out struct {
		Txs []vector         `json:"txs"`
		Go  []map[string]any `json:"go"`
	}
	for i, tx := range txs {
		raw := []map[string]any{}
		for _, e := range results[i].Events {
			attributes := []map[string]any{}
			for _, a := range e.Attributes {
				attributes = append(attributes, map[string]any{"key": a.Key, "value": a.Value, "index": a.Index})
			}
			raw = append(raw, map[string]any{"type": e.Type, "attributes": attributes})
		}
		out.Txs = append(out.Txs, vector{Bytes: tx, Code: results[i].Code, Log: results[i].Log, Gas: fmt.Sprint(results[i].GasUsed), Events: raw})
	}
	for _, msg := range m {
		want := map[string]any{"hash": msg.Hash}
		if r, err := idx.GetByTxHash(common.HexToHash(msg.Hash)); err == nil {
			want["tx_index"], want["msg_index"], want["index"] = r.TxIndex, r.MsgIndex, r.EthTxIndex
			want["failed"], want["gas_used"], want["cumulative_in_tx"] = r.Failed, r.GasUsed, r.CumulativeGasUsed
			want["type"] = msg.AsTransaction().Type()
			block, zero := common.HexToHash("05"), new(big.Int)
			included := rpc.NewRPCTxFromMsgEthTx(msg, block, 5, uint64(r.EthTxIndex), zero, chainID)
			// As GetTransactionByHash does for a transaction in a block.
			included.GasPrice = (*hexutil.Big)(zero)
			want["rpc"] = included
			want["pending"] = rpc.NewRPCTxFromMsgEthTx(msg, common.Hash{}, 0, 0, nil, chainID)
			if from, err := msg.GetSender(chainID); err == nil {
				want["from"] = from
				if msg.AsTransaction().To() == nil {
					want["created"] = crypto.CreateAddress(from, msg.AsTransaction().Nonce())
				}
			}
		}
		out.Go = append(out.Go, want)
	}
	bz, err := json.MarshalIndent(out, "", " ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(os.Getenv("VECTORS"), bz, 0o644))
}
