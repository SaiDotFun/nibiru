package govectors

import (
	"crypto/ecdsa"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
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

// ethRecorder sends signed transactions from one account.
type ethRecorder struct {
	*runner
	key    *ecdsa.PrivateKey
	sender gethcommon.Address
	file   ethTxFile
}

func newEthRecorder(t *testing.T) *ethRecorder {
	// The well-known first development key.
	key, err := crypto.HexToECDSA("ac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80")
	require.NoError(t, err)
	e := &ethRecorder{runner: newRunner(t), key: key, sender: crypto.PubkeyToAddress(key.PublicKey)}
	e.fund(e.sender, nibi(1_000_000))
	e.account(e.sender, 0, nil)

	// The keeper reads the coinbase from the proposer, and genesis makes a random one.
	validator, err := stakingtypes.NewValidator(e.cfg.BlockCoinbase.Bytes(),
		ed25519.GenPrivKeyFromSecret([]byte("proposer")).PubKey(), stakingtypes.Description{})
	require.NoError(t, err)
	e.deps.App.StakingKeeper.SetValidator(e.ctx, validator)
	require.NoError(t, e.deps.App.StakingKeeper.SetValidatorByConsAddr(e.ctx, validator))
	proposer, err := validator.GetConsAddr()
	require.NoError(t, err)
	header := e.ctx.BlockHeader()
	header.ProposerAddress = proposer
	e.ctx = e.ctx.WithBlockHeader(header)
	return e
}

func (e *ethRecorder) begin() {
	blockHash := crypto.Keccak256Hash([]byte("block"))
	e.ctx = e.ctx.WithHeaderHash(blockHash[:])
	e.cfg = e.deps.EvmKeeper.GetEVMConfig(e.ctx) // EthereumTx uses the keeper's own coinbase
	e.runner.begin()
	e.file = ethTxFile{Block: e.out.Block, BlockHash: blockHash, State: e.out.State,
		StartDelta: e.deps.App.BankKeeper.WeiBlockDelta(e.ctx).String()}
}

// send runs one transaction. mark is the number of events before it.
func (e *ethRecorder) send(in tx, txType uint8, mark int, price, tip *big.Int) {
	t, k, name, chain := e.t, e.deps.EvmKeeper, in.name, e.cfg.ChainConfig.ChainID
	if in.value == nil {
		in.value = new(big.Int)
	}
	nonce := k.GetAccNonce(e.ctx, e.sender)
	list := in.accessList
	var inner gethcore.TxData
	switch txType {
	case gethcore.LegacyTxType:
		list = nil
		inner = &gethcore.LegacyTx{Nonce: nonce, GasPrice: price, Gas: in.gas, To: in.to, Value: in.value, Data: in.data}
	case gethcore.AccessListTxType:
		inner = &gethcore.AccessListTx{ChainID: chain, Nonce: nonce, GasPrice: price, Gas: in.gas, To: in.to,
			Value: in.value, Data: in.data, AccessList: list}
	default:
		inner = &gethcore.DynamicFeeTx{ChainID: chain, Nonce: nonce, GasFeeCap: price, GasTipCap: tip, Gas: in.gas,
			To: in.to, Value: in.value, Data: in.data, AccessList: list}
		if sum := new(big.Int).Add(e.cfg.BaseFeeWei, tip); sum.Cmp(price) < 0 {
			price = sum
		}
	}
	signed, err := gethcore.SignNewTx(e.key, gethcore.LatestSignerForChainID(chain), inner)
	require.NoError(t, err, name)
	msg := new(evm.MsgEthereumTx)
	require.NoError(t, msg.FromEthereumTx(signed), name)
	msg.From = e.sender.Hex()

	// The ante handler takes the full cost and bumps the nonce.
	cost := uint256.MustFromBig(new(big.Int).Mul(price, new(big.Int).SetUint64(in.gas)))
	require.NoError(t, e.deps.App.BankKeeper.SubWei(e.ctx, e.sender.Bytes(), cost), name)
	e.deps.App.BankKeeper.AddWei(e.ctx, evm.FEE_COLLECTOR_ADDR.Bytes(), cost)
	acc := k.GetAccount(e.ctx, e.sender)
	acc.Nonce++
	require.NoError(t, k.SetAccount(e.ctx, e.sender, *acc), name)
	before := e.diff()

	txBytes := []byte("cosmos " + name)
	manager := sdk.NewEventManager()
	ctx := e.ctx.WithEventManager(manager).
		WithTxBytes(txBytes).
		WithValue(evm.CtxKeyEvmEventTruncationMark, mark).
		WithGasMeter(sdk.NewGasMeter(in.gas)).
		WithKVGasConfig(storetypes.GasConfig{}).
		WithTransientKVGasConfig(storetypes.GasConfig{})
	resp, err := k.EthereumTx(sdk.WrapSDKContext(ctx), msg)
	require.NoError(t, err, name)
	encoded, err := resp.Marshal()
	require.NoError(t, err, name)
	cosmosHash := sha256.Sum256(txBytes)
	if list == nil {
		list = gethcore.AccessList{}
	}
	e.file.Txs = append(e.file.Txs, ethTxRecord{
		txRecord: txRecord{
			Name: name, From: e.sender, To: in.to, Nonce: nonce, Value: in.value.String(), GasLimit: in.gas,
			GasPrice: price.Uint64(), Data: in.data, AccessList: list, GasUsed: resp.GasUsed,
			VMError: resp.VmError, Ret: resp.Ret, Logs: []logRecord{}, Events: recordEvents(manager.Events()),
			Diff: e.diff(), Before: before,
		},
		TxType: signed.Type(), EthHash: signed.Hash(), CosmosHash: cosmosHash[:], AnteEvents: mark,
		Response: encoded,
	})
}

// end runs the end block and writes or compares the file.
func (e *ethRecorder) end(path string, large bool) {
	manager := sdk.NewEventManager()
	e.deps.EvmKeeper.EndBlock(e.ctx.WithEventManager(manager), sdk.RequestEndBlock{})
	e.file.EndEvents, e.file.EndDiff = recordEvents(manager.Events()), e.diff()
	got, err := json.Marshal(e.file)
	require.NoError(e.t, err)
	if large || os.Getenv("UPDATE_VECTORS") != "" {
		require.NoError(e.t, os.WriteFile(path, append(got, '\n'), 0o644))
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(e.t, err)
	require.Equal(e.t, string(want), string(got)+"\n", "stale, set UPDATE_VECTORS=1")
}

func TestEthereumTx(t *testing.T) {
	e := newEthRecorder(t)
	e.fund(bob, nibi(1))
	e.account(bob, 0, nil)
	logger, reverter := addr(0xf200), addr(0xf201)
	e.account(logger, 1, asm(3, 2, 1, 32, 0, vm.LOG2, 0, 0, vm.LOG0, 7, 0, vm.MSTORE, 32, 0, vm.RETURN))
	e.account(reverter, 1, asm(3, 2, 1, 32, 0, vm.LOG2, 0, 0, vm.REVERT))
	e.begin()

	price := big.NewInt(1_000_000_000_000)
	run := func(name string, mark int, to *gethcommon.Address, value int64, gas uint64, data []byte, txType uint8) {
		e.send(tx{name: name, to: to, value: big.NewInt(value), gas: gas, data: data}, txType, mark, price, big.NewInt(1))
	}
	for _, txType := range []uint8{gethcore.LegacyTxType, gethcore.AccessListTxType, gethcore.DynamicFeeTxType} {
		run("transfer", 5, &bob, 1_000_000_000_001, 50_000, nil, txType)
		run("logs", 5, &logger, 0, 100_000, []byte{1}, txType)
		run("deploy", 5, nil, 0, 200_000, deploy(asm(vm.STOP)), txType)
	}
	run("empty call", 5, &bob, 0, 21_000, nil, 2)
	run("reverted", 5, &reverter, 0, 100_000, []byte{1}, 2)
	run("reverted, few ante events", 1, &reverter, 0, 100_000, []byte{1}, 2)
	run("reverted, no ante events", 0, &reverter, 0, 100_000, []byte{1}, 2)
	run("stack underflow", 5, nil, 0, 100_000, asm(1, vm.ADD), 2)
	run("destroyed with value", 5, nil, 5, 100_000, asm(vm.ADDRESS, vm.SELFDESTRUCT), 2)
	odd, err := embeds.SmartContract_FunToken.ABI.Pack("whoAmI", strings.Join(oddBytes, ""))
	require.NoError(t, err)
	run("odd bytes in the error", 5, &precompile.PrecompileAddr_FunToken, 0, 1_000_000, odd, 2)
	run("last logs", 5, &logger, 0, 100_000, []byte{1}, 2)
	e.end("../testdata/ethereum_tx.json", false)
}

func TestRandomEthereumTx(t *testing.T) {
	rng, count, path, large := seeded("random_ethereum_tx", 1, 60)
	e := newEthRecorder(t)
	e.randomHeader(rng)
	g := randomPool(e.runner, rng)
	e.begin()
	for i := range count {
		in := g.message()
		in.name = fmt.Sprintf("random %d", i)
		price := big.NewInt(1_000_000_000_000 + rng.Int63n(2_000_000_000_000))
		tip := big.NewInt(rng.Int63n(price.Int64()))
		e.send(in, uint8(rng.Intn(3)), rng.Intn(6), price, tip)
	}
	e.end(path, large)
}
