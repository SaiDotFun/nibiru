package govectors

import (
	"crypto/sha256"
	"encoding/json"
	"math/big"
	"os"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// ethTxRecord is one `MsgEthereumTx`, from after the ante handler to its
// response.
type ethTxRecord struct {
	txRecord
	TxType     uint8           `json:"tx_type"`
	EthHash    gethcommon.Hash `json:"eth_hash"`
	CosmosHash hexBytes        `json:"cosmos_hash"`
	AnteEvents int             `json:"ante_events"`
	Response   hexBytes        `json:"response"`
}

type ethTxFile struct {
	Block     block           `json:"block"`
	BlockHash gethcommon.Hash `json:"block_hash"`
	State     records         `json:"state"`
	// StartDelta is the wei created by funding the test accounts.
	StartDelta string        `json:"start_delta"`
	Txs        []ethTxRecord `json:"txs"`
	EndEvents  []eventRecord `json:"end_events"`
	EndDiff    records       `json:"end_diff"`
}

func (r *runner) diff() records {
	out, now := records{}, r.dump()
	for key, value := range now {
		if old, ok := r.last[key]; !ok || string(old) != string(value) {
			v := hexBytes(value)
			out[gethcommon.Bytes2Hex([]byte(key))] = &v
		}
	}
	for key := range r.last {
		if _, ok := now[key]; !ok {
			out[gethcommon.Bytes2Hex([]byte(key))] = nil
		}
	}
	r.last = now
	return out
}

func recordEvents(events sdk.Events) []eventRecord {
	out := []eventRecord{}
	for _, e := range events {
		ev := eventRecord{Kind: e.Type}
		for _, a := range e.Attributes {
			ev.Attributes = append(ev.Attributes, [2]string{a.Key, a.Value})
		}
		out = append(out, ev)
	}
	return out
}

func TestEthereumTx(t *testing.T) {
	r := newRunner(t)
	k := r.deps.EvmKeeper
	// The well-known first development key.
	key, err := crypto.HexToECDSA("ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	require.NoError(t, err)
	sender := crypto.PubkeyToAddress(key.PublicKey)
	r.fund(sender, nibi(1_000))
	r.account(sender, 0, nil)
	r.fund(bob, nibi(1))
	r.account(bob, 0, nil)
	logger, reverter := addr(0xf200), addr(0xf201)
	r.account(logger, 1, asm(3, 2, 1, 32, 0, vm.LOG2, 0, 0, vm.LOG0, 7, 0, vm.MSTORE, 32, 0, vm.RETURN))
	r.account(reverter, 1, asm(3, 2, 1, 32, 0, vm.LOG2, 0, 0, vm.REVERT))

	blockHash := crypto.Keccak256Hash([]byte("block"))
	r.ctx = r.ctx.WithHeaderHash(blockHash[:])
	r.cfg = k.GetEVMConfig(r.ctx) // EthereumTx uses the keeper's own coinbase
	r.begin()
	file := ethTxFile{Block: r.out.Block, BlockHash: blockHash, State: r.out.State,
		StartDelta: r.deps.App.BankKeeper.WeiBlockDelta(r.ctx).String()}

	signer := gethcore.LatestSignerForChainID(r.cfg.ChainConfig.ChainID)
	price := big.NewInt(1_000_000_000_000)
	run := func(name string, mark int, to *gethcommon.Address, value *big.Int, gas uint64, data []byte, txType uint8) {
		nonce := k.GetAccNonce(r.ctx, sender)
		var inner gethcore.TxData
		switch txType {
		case gethcore.LegacyTxType:
			inner = &gethcore.LegacyTx{Nonce: nonce, GasPrice: price, Gas: gas, To: to, Value: value, Data: data}
		case gethcore.AccessListTxType:
			inner = &gethcore.AccessListTx{ChainID: r.cfg.ChainConfig.ChainID, Nonce: nonce, GasPrice: price, Gas: gas, To: to, Value: value, Data: data}
		default:
			inner = &gethcore.DynamicFeeTx{ChainID: r.cfg.ChainConfig.ChainID, Nonce: nonce, GasFeeCap: price, GasTipCap: big.NewInt(1), Gas: gas, To: to, Value: value, Data: data}
		}
		signed, err := gethcore.SignNewTx(key, signer, inner)
		require.NoError(t, err, name)
		msg := new(evm.MsgEthereumTx)
		require.NoError(t, msg.FromEthereumTx(signed), name)
		msg.From = sender.Hex()

		// The ante handler takes the full cost and bumps the nonce.
		cost := uint256.MustFromBig(new(big.Int).Mul(price, new(big.Int).SetUint64(gas)))
		require.NoError(t, r.deps.App.BankKeeper.SubWei(r.ctx, sender.Bytes(), cost), name)
		r.deps.App.BankKeeper.AddWei(r.ctx, evm.FEE_COLLECTOR_ADDR.Bytes(), cost)
		acc := k.GetAccount(r.ctx, sender)
		acc.Nonce++
		require.NoError(t, k.SetAccount(r.ctx, sender, *acc), name)
		before := r.diff()

		txBytes := []byte("cosmos " + name)
		manager := sdk.NewEventManager()
		ctx := r.ctx.WithEventManager(manager).
			WithTxBytes(txBytes).
			WithValue(evm.CtxKeyEvmEventTruncationMark, mark).
			WithGasMeter(sdk.NewGasMeter(gas)).
			WithKVGasConfig(storetypes.GasConfig{}).
			WithTransientKVGasConfig(storetypes.GasConfig{})
		resp, err := k.EthereumTx(sdk.WrapSDKContext(ctx), msg)
		require.NoError(t, err, name)
		encoded, err := resp.Marshal()
		require.NoError(t, err, name)
		cosmosHash := sha256.Sum256(txBytes)
		file.Txs = append(file.Txs, ethTxRecord{
			txRecord: txRecord{
				Name: name, From: sender, To: to, Nonce: nonce, Value: value.String(), GasLimit: gas,
				GasPrice: price.Uint64(), Data: data, AccessList: gethcore.AccessList{}, GasUsed: resp.GasUsed,
				VMError: resp.VmError, Ret: resp.Ret, Logs: []logRecord{}, Events: recordEvents(manager.Events()),
				Diff: r.diff(),
			},
			TxType: signed.Type(), EthHash: signed.Hash(), CosmosHash: cosmosHash[:], AnteEvents: mark,
			Response: encoded,
		})
		file.Txs[len(file.Txs)-1].Before = before
	}
	zero := new(big.Int)
	for _, txType := range []uint8{gethcore.LegacyTxType, gethcore.AccessListTxType, gethcore.DynamicFeeTxType} {
		run("transfer", 5, &bob, big.NewInt(1_000_000_000_001), 50_000, nil, txType)
		run("logs", 5, &logger, zero, 100_000, []byte{1}, txType)
		run("deploy", 5, nil, zero, 200_000, deploy(asm(vm.STOP)), txType)
	}
	run("empty call", 5, &bob, zero, 21_000, nil, 2)
	run("reverted", 5, &reverter, zero, 100_000, []byte{1}, 2)
	run("reverted, few ante events", 1, &reverter, zero, 100_000, []byte{1}, 2)
	run("reverted, no ante events", 0, &reverter, zero, 100_000, []byte{1}, 2)
	run("stack underflow", 5, nil, zero, 100_000, asm(1, vm.ADD), 2)
	run("destroyed with value", 5, nil, big.NewInt(5), 100_000, asm(vm.ADDRESS, vm.SELFDESTRUCT), 2)
	run("last logs", 5, &logger, zero, 100_000, []byte{1}, 2)

	manager := sdk.NewEventManager()
	k.EndBlock(r.ctx.WithEventManager(manager), sdk.RequestEndBlock{})
	file.EndEvents, file.EndDiff = recordEvents(manager.Events()), r.diff()

	got, err := json.Marshal(file)
	require.NoError(t, err)
	const path = "../testdata/ethereum_tx.json"
	if os.Getenv("UPDATE_VECTORS") != "" {
		require.NoError(t, os.WriteFile(path, append(got, '\n'), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got)+"\n", "stale, set UPDATE_VECTORS=1")
}
