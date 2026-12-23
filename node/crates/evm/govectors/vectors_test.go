// Package govectors runs EVM messages through the Go keeper and records what
// they do, so the Rust crate beside it can be compared record by record.
//
//	UPDATE_VECTORS=1 go test ./node/crates/evm/govectors
//
// Without UPDATE_VECTORS the test fails if the checked-in file is stale.
// VECTOR_DIR and VECTOR_SEED write a larger random run into another directory.
package govectors

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math/big"
	"math/rand"
	"os"
	"strconv"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmstate"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
)

type (
	hexBytes = hexutil.Bytes
	// records maps a flat key (hex) to its value; nil is a deletion.
	records map[string]*hexBytes

	block struct {
		Height     uint64             `json:"height"`
		TimeNanos  int64              `json:"time_nanos"`
		ChainID    string             `json:"chain_id"`
		EvmChainID uint64             `json:"evm_chain_id"`
		Coinbase   gethcommon.Address `json:"coinbase"`
		GasLimit   uint64             `json:"gas_limit"`
		BaseFee    uint64             `json:"base_fee"`
		LastCommit hexBytes           `json:"last_commit_hash"`
		PrevRandao gethcommon.Hash    `json:"prevrandao"`
	}
	logRecord struct {
		Address gethcommon.Address `json:"address"`
		Topics  []gethcommon.Hash  `json:"topics"`
		Data    hexBytes           `json:"data"`
	}
	eventRecord struct {
		Kind       string      `json:"kind"`
		Attributes [][2]string `json:"attributes"`
	}
	txRecord struct {
		Name       string              `json:"name"`
		From       gethcommon.Address  `json:"from"`
		To         *gethcommon.Address `json:"to"`
		Nonce      uint64              `json:"nonce"`
		Value      string              `json:"value"`
		GasLimit   uint64              `json:"gas_limit"`
		GasPrice   uint64              `json:"gas_price"`
		Data       hexBytes            `json:"data"`
		AccessList gethcore.AccessList `json:"access_list"`

		GasUsed uint64        `json:"gas_used"`
		VMError string        `json:"vm_error"`
		Ret     hexBytes      `json:"ret"`
		Logs    []logRecord   `json:"logs"`
		Events  []eventRecord `json:"events"`
		Diff    records       `json:"diff"`
		// Uncompared marks a result that is not compared.
		Uncompared bool `json:"uncompared,omitempty"`
		// Before holds what changed since the last transaction.
		Before      records     `json:"before,omitempty"`
		WasmQueries []wasmQuery `json:"wasm_queries,omitempty"`
	}
	vectorFile struct {
		Block    block      `json:"block"`
		State    records    `json:"state"`
		Txs      []txRecord `json:"txs"`
		LimitABI bool       `json:"limit_abi"`
		// WasmFiles are the contracts stored before the first transaction.
		WasmFiles []string `json:"wasm_files,omitempty"`
	}
)

type runner struct {
	t    *testing.T
	deps evmtest.TestDeps
	ctx  sdk.Context
	cfg  evmstate.EVMConfig
	out  vectorFile
	last map[string][]byte
	// stores are the Cosmos stores to record.
	stores []string
	// before, if set, sees each message before it runs.
	before func(core.Message)
}

func (r *runner) store(name string) sdk.KVStore {
	for _, key := range r.deps.App.GetStoreKeys() {
		if key.Name() == name {
			return r.ctx.KVStore(key)
		}
	}
	r.t.Fatalf("no store %s", name)
	return nil
}

func (r *runner) dump() map[string][]byte {
	out := map[string][]byte{}
	for _, name := range r.stores {
		it := r.store(name).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			key := flat.LiveKey(name, it.Key())[1:]
			out[string(key)] = bytes.Clone(it.Value())
		}
		_ = it.Close()
	}
	return out
}

func newRunner(t *testing.T, more ...string) *runner {
	cleared := []string{"acc", "bank", "evm"}
	r := &runner{t: t, deps: evmtest.NewTestDeps(), stores: append(cleared, more...)}
	params := r.deps.EvmKeeper.GetParams(r.deps.Ctx())
	r.ctx = r.deps.Ctx().
		WithBlockHeight(1_234).
		WithBlockTime(time.Unix(1_800_000_000, 987_654_321).UTC()).
		WithGasMeter(sdk.NewInfiniteGasMeter())
	header := r.ctx.BlockHeader()
	header.LastCommitHash = nil
	r.ctx = r.ctx.WithBlockHeader(header)

	// Genesis holds random validator keys. Start from empty stores instead.
	for _, name := range cleared {
		r.clear(name)
	}
	require.NoError(t, r.deps.EvmKeeper.SetParams(r.ctx, params))
	require.NoError(t, r.deps.App.AccountKeeper.SetParams(r.ctx, authtypes.DefaultParams()))

	r.cfg = r.deps.EvmKeeper.GetEVMConfig(r.ctx)
	r.cfg.BlockCoinbase = gethcommon.HexToAddress("0xc0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0c0")
	return r
}

func (r *runner) clear(name string) {
	store := r.store(name)
	var keys [][]byte
	it := store.Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		keys = append(keys, bytes.Clone(it.Key()))
	}
	_ = it.Close()
	for _, key := range keys {
		store.Delete(key)
	}
}

// randomHeader gives the block a random time and hash of the last commit.
func (r *runner) randomHeader(rng *rand.Rand) {
	header := r.ctx.BlockHeader()
	header.Time = time.Unix(0, rng.Int63()).UTC()
	header.LastCommitHash = nil
	if rng.Intn(4) > 0 {
		header.LastCommitHash = make([]byte, 32)
		rng.Read(header.LastCommitHash)
	}
	r.ctx = r.ctx.WithBlockHeader(header)
}

// begin records the block and the starting state.
func (r *runner) begin() {
	r.out.Block = r.block()
	r.out.LimitABI = r.deps.EvmKeeper.PrecompileABILimitActive(r.ctx)
	r.last = r.dump()
	r.out.State = records{}
	for key, value := range r.last {
		v := hexBytes(value)
		r.out.State[hexutil.Encode([]byte(key))] = &v
	}
}

func (r *runner) block() block {
	obj := r.deps.EvmKeeper.NewEVM(r.ctx, core.Message{
		GasPrice: big.NewInt(0), Value: big.NewInt(0),
	}, r.cfg, nil, nil)
	return block{
		Height:     uint64(r.ctx.BlockHeight()),
		TimeNanos:  r.ctx.BlockTime().UnixNano(),
		ChainID:    r.ctx.ChainID(),
		EvmChainID: r.cfg.ChainConfig.ChainID.Uint64(),
		Coinbase:   r.cfg.BlockCoinbase,
		GasLimit:   obj.Context.GasLimit,
		BaseFee:    r.cfg.BaseFeeWei.Uint64(),
		LastCommit: r.ctx.BlockHeader().LastCommitHash,
		PrevRandao: *obj.Context.Random,
	}
}

// blockHash stands in for staking's historical headers.
func blockHash(n uint64) gethcommon.Hash {
	return crypto.Keccak256Hash(new(big.Int).SetUint64(n).FillBytes(make([]byte, 8)))
}

type tx struct {
	name       string
	from       gethcommon.Address
	to         *gethcommon.Address
	value      *big.Int
	gas        uint64
	data       []byte
	accessList gethcore.AccessList
}

func (r *runner) run(in tx) txRecord {
	if in.value == nil {
		in.value = new(big.Int)
	}
	if in.gas == 0 {
		in.gas = 1_000_000
	}
	msg := core.Message{
		From: in.from, To: in.to, Value: in.value, GasLimit: in.gas, Data: in.data,
		Nonce: r.deps.EvmKeeper.GetAccNonce(r.ctx, in.from), AccessList: in.accessList,
		GasPrice: big.NewInt(1_000_000_000_007), GasFeeCap: big.NewInt(0), GasTipCap: big.NewInt(0),
	}
	if r.before != nil {
		r.before(msg)
	}
	manager := sdk.NewEventManager()
	r.ctx = r.ctx.WithEventManager(manager)
	// The meter and prices that the ante handler sets for a transaction.
	ctx := r.ctx.WithGasMeter(sdk.NewGasMeter(in.gas)).
		WithKVGasConfig(storetypes.GasConfig{}).
		WithTransientKVGasConfig(storetypes.GasConfig{})
	sdb := r.deps.EvmKeeper.NewSDB(ctx, evmstate.TxConfig{})
	obj := r.deps.EvmKeeper.NewEVM(r.ctx, msg, r.cfg, nil, sdb)
	obj.Context.GetHash = blockHash
	resp, err := r.deps.EvmKeeper.ApplyEvmMsg(msg, obj, evm.COMMIT_ETH_TX)
	require.NoError(r.t, err, in.name)

	rec := txRecord{
		Name: in.name, From: in.from, To: in.to, Nonce: msg.Nonce, Value: in.value.String(),
		GasLimit: in.gas, GasPrice: msg.GasPrice.Uint64(), Data: in.data,
		AccessList: in.accessList, GasUsed: resp.GasUsed, VMError: resp.VmError, Ret: resp.Ret,
		Logs: []logRecord{}, Events: []eventRecord{}, Diff: records{},
	}
	if rec.AccessList == nil {
		rec.AccessList = gethcore.AccessList{}
	}
	if marker := []byte(".go:"); bytes.Contains([]byte(rec.VMError), marker) || bytes.Contains(rec.Ret, marker) {
		rec.VMError, rec.Ret, rec.Uncompared = "", nil, true
	}
	for _, l := range sdb.Logs() {
		rec.Logs = append(rec.Logs, logRecord{l.Address, append([]gethcommon.Hash{}, l.Topics...), l.Data})
	}
	for _, e := range manager.Events() {
		ev := eventRecord{Kind: e.Type}
		for _, a := range e.Attributes {
			ev.Attributes = append(ev.Attributes, [2]string{a.Key, a.Value})
		}
		rec.Events = append(rec.Events, ev)
	}
	now := r.dump()
	for key, value := range now {
		if old, ok := r.last[key]; !ok || !bytes.Equal(old, value) {
			v := hexBytes(value)
			rec.Diff[hexutil.Encode([]byte(key))] = &v
		}
	}
	for key := range r.last {
		if _, ok := now[key]; !ok {
			rec.Diff[hexutil.Encode([]byte(key))] = nil
		}
	}
	r.last = now
	r.out.Txs = append(r.out.Txs, rec)
	return rec
}

func (r *runner) fund(addr gethcommon.Address, wei *big.Int) {
	r.deps.App.BankKeeper.AddWei(r.ctx, addr.Bytes(), uint256.MustFromBig(wei))
}

func (r *runner) account(addr gethcommon.Address, nonce uint64, code []byte) {
	acc := evmstate.NewEmptyAccount()
	acc.Nonce = nonce
	acc.BalanceNwei = r.deps.EvmKeeper.GetWeiBalance(r.ctx, addr)
	if len(code) > 0 {
		hash := crypto.Keccak256(code)
		acc.CodeHash = hash
		r.deps.EvmKeeper.SetCode(r.ctx, hash, code)
	}
	require.NoError(r.t, r.deps.EvmKeeper.SetAccount(r.ctx, addr, *acc))
}

func nibi(n int64) *big.Int {
	return sdkmath.NewInt(n).Mul(sdkmath.NewInt(1_000_000_000_000_000_000)).BigInt()
}

func (r *runner) save(path string) { save(r.t, path, r.out) }

func (r *runner) saveOrCompare(path string) { saveOrCompare(r.t, path, r.out) }

func save(t *testing.T, path string, value any) {
	bz, err := json.Marshal(value)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(path, append(bz, '\n'), 0o644))
}

func saveOrCompare(t *testing.T, path string, value any) {
	if os.Getenv("UPDATE_VECTORS") != "" {
		save(t, path, value)
		return
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	got, err := json.Marshal(value)
	require.NoError(t, err)
	require.True(t, bytes.Equal(bytes.TrimSpace(want), got), "%s is stale, set UPDATE_VECTORS=1", path)
}

func TestScenarios(t *testing.T) {
	r := newRunner(t)
	scenarios(r)
	r.saveOrCompare("../testdata/scenarios.json")
}

func TestOpcodes(t *testing.T) {
	r := newRunner(t)
	opcodes(r)
	r.saveOrCompare("../testdata/opcodes.json")
}

func TestPrevRandao(t *testing.T) {
	r, rng := newRunner(t), rand.New(rand.NewSource(1))
	blocks := []block{r.block()}
	for range 199 {
		r.randomHeader(rng)
		if rng.Intn(8) == 0 { // before 1970
			r.ctx = r.ctx.WithBlockTime(time.Unix(0, -rng.Int63()))
		}
		blocks = append(blocks, r.block())
	}
	saveOrCompare(t, "../testdata/prevrandao.json", blocks)
}

func TestRandomPrograms(t *testing.T) {
	random(t, "random", 1, 120, func(r *runner, rng *rand.Rand, count int) {
		randomPrograms(r, rng, count)
	})
}

// seeded returns the generator, count and file of a random run: a small one to
// check in, or with VECTOR_DIR and VECTOR_SEED a large one elsewhere.
func seeded(name string, seed int64, small int) (rng *rand.Rand, count int, path string, large bool) {
	dir := os.Getenv("VECTOR_DIR")
	if dir == "" {
		return rand.New(rand.NewSource(seed)), small, "../testdata/" + name + ".json", false
	}
	seed, _ = strconv.ParseInt(os.Getenv("VECTOR_SEED"), 10, 64)
	return rand.New(rand.NewSource(seed)), 1_500, fmt.Sprintf("%s/%s-%d.json", dir, name, seed), true
}

func random(t *testing.T, name string, seed int64, small int, record func(*runner, *rand.Rand, int)) {
	rng, count, path, large := seeded(name, seed, small)
	r := newRunner(t)
	r.randomHeader(rng)
	record(r, rng, count)
	if large {
		r.save(path)
		return
	}
	r.saveOrCompare(path)
}
