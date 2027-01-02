package capture_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"maps"
	"math/big"
	"slices"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/embeds"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	clienttx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/delta"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	signingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	"github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const chainID = eth.EIP155ChainID_Testnet

// flatCopy is the live records of a flat store. Only the capture feeds it.
type flatCopy struct {
	flat.Reader // iterators are not used
	height      int64
	stores      map[string]map[string][]byte
}

func (f *flatCopy) Height() int64 { return f.height }

func (f *flatCopy) Get(store string, key []byte) (flat.Value, error) {
	v, ok := f.stores[store][string(key)]
	return flat.Value{Present: ok, Bytes: v}, nil
}

// apply reduces an entry to its net change and applies it.
func (f *flatCopy) apply(t testing.TB, e journal.Entry) flat.Delta {
	t.Helper()
	block := delta.NewBlock(f)
	for _, s := range e.Stores {
		for _, w := range s.Writes {
			if w.New.Present {
				block.Set(s.Store, w.Key, w.New.Bytes)
			} else {
				block.Delete(s.Store, w.Key)
			}
		}
	}
	d, err := block.Prepare(e.Height())
	require.NoError(t, err)
	for _, s := range d.Stores {
		if f.stores[s.Store] == nil {
			f.stores[s.Store] = map[string][]byte{}
		}
		for _, c := range s.Changes {
			if c.New.Present {
				f.stores[s.Store][string(c.Key)] = c.New.Bytes
			} else {
				delete(f.stores[s.Store], string(c.Key))
			}
		}
	}
	f.height = e.Height()
	return d
}

// chain runs the real app on IAVL with a capture that feeds a real journal,
// and checks a flat copy built from that journal after every block.
type chain struct {
	*app.NibiruApp
	t       testing.TB
	db      dbm.DB
	opts    sims.AppOptionsMap
	journal *journal.Journal
	copy    *flatCopy

	acc    evmtest.EthPrivKeyAcc
	seq    uint64
	valset []abci.VoteInfo

	now     time.Time
	parent  []byte
	last    *abci.RequestFinalizeBlock
	writes  map[string]int // captured writes per store
	changes map[string]int // net changes per store
}

func newChain(t *testing.T) *chain {
	t.Helper()
	j, err := journal.Open(t.TempDir()+"/journal", nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, j.Close()) })
	c := &chain{
		t: t, db: dbm.NewMemDB(), opts: sims.AppOptionsMap{flags.FlagHome: t.TempDir()},
		journal: j, copy: &flatCopy{stores: map[string]map[string][]byte{}},
		acc: evmtest.NewEthPrivAcc(), now: time.Now().UTC(),
		writes: map[string]int{}, changes: map[string]int{},
	}
	c.open()
	c.init(c.genesis())
	return c
}

// Generate one validator set so two apps can start from the same genesis.
func (c *chain) genesis() []byte {
	t := c.t
	gen := c.DefaultGenesis()
	cdc := c.AppCodec()
	gen[epochs.ModuleName] = cdc.MustMarshalJSON(epochs.DefaultGenesisFromTime(c.now))
	owner := c.acc.NibiruAddr.String()
	gen[sudo.ModuleName] = cdc.MustMarshalJSON(&sudo.GenesisState{Sudoers: sudo.Sudoers{
		Root:  owner,
		Roles: []sudo.RoleMembers{{Role: sudo.RoleWasmDeployer, Members: []string{owner}}},
	}})
	gen, err := testapp.GenesisStateWithSingleValidator(cdc, gen)
	require.NoError(t, err)
	// The validator signs blocks, which needs a slashing record.
	var staking stakingtypes.GenesisState
	cdc.MustUnmarshalJSON(gen[stakingtypes.ModuleName], &staking)
	slashing := slashingtypes.DefaultGenesisState()
	for _, val := range staking.Validators {
		cons, err := val.GetConsAddr()
		require.NoError(t, err)
		slashing.SigningInfos = append(slashing.SigningInfos, slashingtypes.SigningInfo{
			Address:              cons.String(),
			ValidatorSigningInfo: slashingtypes.ValidatorSigningInfo{Address: cons.String()},
		})
		c.valset = append(c.valset, abci.VoteInfo{
			Validator: abci.Validator{Address: cons, Power: 1}, BlockIdFlag: tmproto.BlockIDFlagCommit,
		})
	}
	gen[slashingtypes.ModuleName] = cdc.MustMarshalJSON(slashing)
	state, err := json.Marshal(gen)
	require.NoError(t, err)
	return state
}

func (c *chain) init(state []byte) {
	t := c.t
	c.InitChain(abci.RequestInitChain{
		Time: c.now, ChainId: chainID, ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state,
	})
	ctx := c.NewContext(false, tmproto.Header{ChainID: chainID, Time: c.now})
	require.NoError(t, testapp.FundAccount(c.BankKeeper, ctx, c.acc.NibiruAddr,
		sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1e15))))
}

// open starts the app on the chain's database and attaches a new capture.
func (c *chain) open() {
	c.t.Helper()
	c.NibiruApp = app.NewNibiruApp(log.NewNopLogger(), c.db, nil, true, c.opts, baseapp.SetChainID(chainID))
	require.NoError(c.t, capture.Attach(c.BaseApp, c.journal))
}

func (c *chain) source() *rootmulti.Store {
	return c.CommitMultiStore().(*rootmulti.Store)
}

func (c *chain) nextRequest(after time.Duration, txs ...[]byte) *abci.RequestFinalizeBlock {
	h := c.LastBlockHeight() + 1
	c.now = c.now.Add(after)
	hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(h))
	appHash := c.LastCommitID().Hash
	req := &abci.RequestFinalizeBlock{
		Height: h, Time: c.now, Hash: hash, Txs: txs,
		Header: &tmproto.Header{
			ChainID: chainID, Height: h, Time: c.now, AppHash: appHash,
			LastBlockId: tmproto.BlockID{Hash: c.parent}, ProposerAddress: c.valset[0].Validator.Address,
		},
	}
	if h > 1 {
		req.DecidedLastCommit = abci.CommitInfo{Votes: c.valset}
	}
	c.parent = hash
	return req
}

func (c *chain) finalize(req *abci.RequestFinalizeBlock) []*abci.ExecTxResult {
	c.t.Helper()
	c.last = req
	res, err := c.ABCIServer().FinalizeBlock(c.t.Context(), req)
	require.NoError(c.t, err)
	return res.TxResults
}

func (c *chain) commit() flat.Delta {
	c.t.Helper()
	_, err := c.ABCIServer().Commit(c.t.Context(), &abci.RequestCommit{})
	require.NoError(c.t, err)
	require.NoError(c.t, c.journal.Err())
	e, err := c.journal.At(c.LastBlockHeight())
	require.NoError(c.t, err)
	require.Equal(c.t, c.LastCommitID().Hash, e.Root)

	d := c.copy.apply(c.t, e)
	for _, s := range e.Stores {
		c.writes[s.Store] += len(s.Writes)
	}
	for _, s := range d.Stores {
		c.changes[s.Store] += len(s.Changes)
	}
	c.requireOldValues(d)
	c.requireSameState()
	return d
}

// requireOldValues checks the old values, which come from the flat copy,
// against the IAVL version before the block.
func (c *chain) requireOldValues(d flat.Delta) {
	c.t.Helper()
	if d.Height == 1 {
		return
	}
	before, err := c.source().CacheMultiStoreWithVersion(d.Height - 1)
	require.NoError(c.t, err)
	keys := c.source().StoreKeysByName()
	for _, s := range d.Stores {
		store := before.GetKVStore(keys[s.Store])
		for _, change := range s.Changes {
			old := store.Get(change.Key)
			require.Equal(c.t, old != nil, change.Old.Present, "%s/%X", s.Store, change.Key)
			require.True(c.t, bytes.Equal(old, change.Old.Bytes), "%s/%X", s.Store, change.Key)
		}
	}
}

// requireSameState compares every record of every committed IAVL store with
// the flat copy, in both directions.
func (c *chain) requireSameState() {
	c.t.Helper()
	height := c.LastBlockHeight()
	info, err := c.source().GetCommitInfo(height)
	require.NoError(c.t, err)
	require.NotEmpty(c.t, info.StoreInfos)
	committed, err := c.source().CacheMultiStoreWithVersion(height)
	require.NoError(c.t, err)
	keys := c.source().StoreKeysByName()
	names := map[string]bool{}
	for _, store := range info.StoreInfos {
		names[store.Name] = true
		records := 0
		it := committed.GetKVStore(keys[store.Name]).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			records++
			got, ok := c.copy.stores[store.Name][string(it.Key())]
			require.True(c.t, ok, "height %d: the capture missed %s/%X", height, store.Name, it.Key())
			require.True(c.t, bytes.Equal(it.Value(), got),
				"height %d: stale value at %s/%X", height, store.Name, it.Key())
		}
		require.NoError(c.t, it.Close())
		require.Len(c.t, c.copy.stores[store.Name], records,
			"height %d: %s has records that IAVL deleted", height, store.Name)
	}
	for name := range c.copy.stores {
		require.True(c.t, names[name], "store %s is not committed", name)
	}
}

func (c *chain) block(after time.Duration, txs ...[]byte) []*abci.ExecTxResult {
	c.t.Helper()
	results := c.finalize(c.nextRequest(after, txs...))
	c.commit()
	return results
}

// ok runs a block whose transactions must all succeed.
func (c *chain) ok(txs ...[]byte) []*abci.ExecTxResult {
	c.t.Helper()
	results := c.block(5*time.Second, txs...)
	for i, res := range results {
		require.Zero(c.t, res.Code, "tx %d: %s", i, res.Log)
	}
	return results
}

func (c *chain) checkCtx() sdk.Context {
	return c.NewContext(true, tmproto.Header{ChainID: chainID, Height: c.LastBlockHeight(), Time: c.now})
}

// tx signs msgs with the next sequence of the test account.
func (c *chain) tx(gas uint64, msgs ...sdk.Msg) []byte {
	c.t.Helper()
	txConfig := c.GetTxConfig()
	mode := txConfig.SignModeHandler().DefaultMode()
	builder := txConfig.NewTxBuilder()
	require.NoError(c.t, builder.SetMsgs(msgs...))
	builder.SetGasLimit(gas)
	builder.SetFeeAmount(sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, int64(gas))))
	require.NoError(c.t, builder.SetSignatures(signingtypes.SignatureV2{
		PubKey: c.acc.PrivKey.PubKey(), Data: &signingtypes.SingleSignatureData{SignMode: mode}, Sequence: c.seq,
	}))
	number := c.AccountKeeper.GetAccount(c.committedCtx(), c.acc.NibiruAddr).GetAccountNumber()
	sig, err := clienttx.SignWithPrivKey(mode, authsigning.SignerData{
		Address: c.acc.NibiruAddr.String(), ChainID: chainID, AccountNumber: number, Sequence: c.seq,
	}, builder, c.acc.PrivKey, txConfig, c.seq)
	require.NoError(c.t, err)
	require.NoError(c.t, builder.SetSignatures(sig))
	bz, err := txConfig.TxEncoder()(builder.GetTx())
	require.NoError(c.t, err)
	c.seq++
	return bz
}

func (c *chain) committedCtx() sdk.Context {
	require.Positive(c.t, c.LastBlockHeight(), "commit genesis before signing")
	return c.checkCtx()
}

// ethTx signs an Ethereum transaction with the next nonce.
func (c *chain) ethTx(to *gethcommon.Address, wei *big.Int, input []byte) []byte {
	c.t.Helper()
	id := c.EvmKeeper.EthChainID(c.committedCtx())
	msg := evm.NewTx(&evm.EvmTxArgs{
		ChainID: id, Nonce: c.seq, To: to, Amount: wei, Input: input,
		GasLimit: 3_000_000, GasPrice: evm.NativeToWei(big.NewInt(1)),
	})
	msg.From = c.acc.EthAddr.Hex()
	require.NoError(c.t, msg.Sign(gethcore.LatestSignerForChainID(id), c.acc.KeyringSigner))
	tx, err := msg.BuildTx(c.GetTxConfig().NewTxBuilder(), evm.EVMBankDenom)
	require.NoError(c.t, err)
	bz, err := c.GetTxConfig().TxEncoder()(tx)
	require.NoError(c.t, err)
	c.seq++
	return bz
}

func unibi(n int64) sdk.Coin { return sdk.NewInt64Coin(appconst.DENOM_UNIBI, n) }

func mustPack(t *testing.T, contract embeds.CompiledEvmContract, method string, args ...any) []byte {
	t.Helper()
	bz, err := contract.ABI.Pack(method, args...)
	require.NoError(t, err)
	return bz
}

// TestCaptureMatchesIAVL runs bank, staking, Wasm and EVM transactions and
// long time jumps. chain.commit compares the full state after every block, so
// a write by any path that the capture does not see fails the test.
func TestCaptureMatchesIAVL(t *testing.T) {
	c := newChain(t)
	owner := c.acc.NibiruAddr
	friend := evmtest.NewEthPrivAcc()
	c.ok()

	// Bank and staking, with a transfer that fails after paying its fee.
	val := c.StakingKeeper.GetAllValidators(c.checkCtx())[0].GetOperator()
	res := c.block(5*time.Second,
		c.tx(500_000, banktypes.NewMsgSend(owner, friend.NibiruAddr, sdk.NewCoins(unibi(1000)))),
		c.tx(500_000, stakingtypes.NewMsgDelegate(owner, val, unibi(5_000_000))),
		c.tx(500_000, banktypes.NewMsgSend(owner, friend.NibiruAddr, sdk.NewCoins(unibi(9e15)))),
	)
	require.Zero(t, res[0].Code, res[0].Log)
	require.Zero(t, res[1].Code, res[1].Log)
	require.NotZero(t, res[2].Code)

	// Contract code and creation in both VMs.
	erc20 := crypto.CreateAddress(c.acc.EthAddr, c.seq)
	c.ok(
		c.ethTx(nil, nil, embeds.SmartContract_TestERC20.Bytecode),
		c.tx(20_000_000, &wasm.MsgStoreCode{Sender: owner.String(), WASMByteCode: testdata.ReflectContractWasm}),
	)
	var codeID uint64
	c.WasmKeeper.IterateCodeInfos(c.checkCtx(), func(id uint64, info wasm.CodeInfo) bool {
		if info.Creator == owner.String() {
			codeID = id
		}
		return false
	})
	require.NotZero(t, codeID)
	c.ok(
		c.ethTx(&erc20, nil, mustPack(t, embeds.SmartContract_TestERC20, "transfer", friend.EthAddr, big.NewInt(7))),
		c.tx(2_000_000, &wasm.MsgInstantiateContract{
			Sender: owner.String(), Admin: owner.String(), CodeID: codeID, Label: "reflect",
			Msg: []byte(`{}`), Funds: sdk.NewCoins(unibi(500)),
		}),
	)
	var contract sdk.AccAddress
	c.WasmKeeper.IterateContractsByCode(c.checkCtx(), codeID, func(addr sdk.AccAddress) bool {
		contract = addr
		return true
	})
	require.NotEmpty(t, contract)

	// A contract that moves coins, a contract that changes its storage, an
	// ERC20 mapped into the bank, and a reverted EVM call.
	reflect := func(msg string) sdk.Msg {
		return &wasm.MsgExecuteContract{Sender: owner.String(), Contract: contract.String(), Msg: []byte(msg)}
	}
	c.ok(
		c.tx(2_000_000, reflect(`{"reflect_msg":{"msgs":[{"bank":{"send":{"to_address":"`+
			friend.NibiruAddr.String()+`","amount":[{"denom":"unibi","amount":"200"}]}}}]}}`)),
		c.tx(5_000_000, &evm.MsgCreateFunToken{
			FromErc20: &eth.EIP55Addr{Address: erc20}, Sender: owner.String(),
		}),
		c.tx(2_000_000, reflect(`{"change_owner":{"owner":"`+friend.NibiruAddr.String()+`"}}`)),
	)
	// The last call fails in the contract, because its owner has changed.
	res = c.block(5*time.Second,
		c.ethTx(&precompile.PrecompileAddr_FunToken, nil, mustPack(t, embeds.SmartContract_FunToken,
			"sendToBank", erc20, big.NewInt(1000), friend.NibiruAddr.String())),
		c.ethTx(&friend.EthAddr, evm.NativeToWei(big.NewInt(3)), nil),
		c.ethTx(&erc20, nil, mustPack(t, embeds.SmartContract_TestERC20, "transferFrom",
			friend.EthAddr, c.acc.EthAddr, big.NewInt(1))),
		c.tx(2_000_000, reflect(`{"change_owner":{"owner":"`+owner.String()+`"}}`)),
	)
	require.Zero(t, res[0].Code, res[0].Log)
	require.Zero(t, res[1].Code, res[1].Log)
	require.NotZero(t, res[3].Code)
	mapped := "erc20/" + erc20.Hex()
	require.Equal(t, int64(1000), c.BankKeeper.GetBalance(c.checkCtx(), friend.NibiruAddr, mapped).Amount.Int64())
	evmFailed := func(res *abci.ExecTxResult) bool {
		var msgs sdk.TxMsgData
		require.NoError(t, msgs.Unmarshal(res.Data))
		var reply evm.MsgEthereumTxResponse
		require.NoError(t, reply.Unmarshal(msgs.MsgResponses[0].Value))
		return reply.VmError != ""
	}
	require.False(t, evmFailed(res[0]))
	require.True(t, evmFailed(res[2]))

	// CheckTx, simulation and queries work on branches that are never written
	// back, so they must leave no trace in the next block.
	c.ok(
		c.tx(2_000_000, stakingtypes.NewMsgUndelegate(owner, val, unibi(1_000_000))),
		c.tx(2_000_000, distrtypes.NewMsgWithdrawDelegatorReward(owner, val)),
	)
	pending := c.tx(500_000, banktypes.NewMsgSend(owner, friend.NibiruAddr, sdk.NewCoins(unibi(1))))
	_, _, err := c.Simulate(pending)
	require.NoError(t, err)
	require.Zero(t, c.CheckTx(abci.RequestCheckTx{Tx: pending}).Code)
	c.ok()
	c.ok(pending)

	// Unbonding matures and the epoch hooks run.
	before := len(c.copy.stores[stakingtypes.StoreKey])
	for range 3 {
		c.block(12 * 24 * time.Hour)
	}
	require.Less(t, len(c.copy.stores[stakingtypes.StoreKey]), before, "no unbonding record was deleted")

	for _, name := range []string{
		"acc", banktypes.StoreKey, stakingtypes.StoreKey, distrtypes.StoreKey,
		slashingtypes.StoreKey, wasm.StoreKey, evm.StoreKey, epochs.StoreKey, sudo.StoreKey,
	} {
		require.Positive(t, c.changes[name], "the blocks do not exercise store %s", name)
	}
	total := func(m map[string]int) (n int) {
		for _, v := range m {
			n += v
		}
		return n
	}
	require.Greater(t, total(c.writes), total(c.changes),
		"listeners report gross writes, the delta must drop the unchanged ones")
	for _, name := range slices.Sorted(maps.Keys(c.writes)) {
		t.Logf("%-22s %6d writes %6d net changes %6d records",
			name, c.writes[name], c.changes[name], len(c.copy.stores[name]))
	}
}

// TestCaptureClosesAtCommit covers the two flushes of a block. FinalizeBlock
// already moves the writes into the live IAVL trees, so old values cannot be
// read there, and Commit flushes whatever was written in between.
func TestCaptureClosesAtCommit(t *testing.T) {
	c := newChain(t)
	c.ok()
	bank := c.source().StoreKeysByName()[banktypes.StoreKey]
	to := evmtest.NewEthPrivAcc().NibiruAddr
	req := c.nextRequest(time.Second, c.tx(500_000, banktypes.NewMsgSend(c.acc.NibiruAddr, to, sdk.NewCoins(unibi(5)))))
	require.Zero(t, c.finalize(req)[0].Code)

	key := append(banktypes.CreateAccountBalancesPrefix(to), appconst.DENOM_UNIBI...)
	require.NotNil(t, c.source().GetCommitKVStore(bank).Get(key), "the live tree already has the new balance")

	c.NewContext(false, *req.Header).KVStore(bank).Set(key, []byte("6"))
	d := c.commit()
	for _, s := range d.Stores {
		for _, change := range s.Changes {
			if s.Store == banktypes.StoreKey && bytes.Equal(change.Key, key) {
				require.False(t, change.Old.Present)
				require.Equal(t, "6", string(change.New.Bytes), "the later write wins")
				return
			}
		}
	}
	t.Fatal("the delta lacks the new balance")
}

// TestCaptureOnReplayAfterPartialCommit loses the metadata of a commit whose
// IAVL stores were already saved. The node then replays the block on stores
// that are at the new version, and the capture must record the same entry.
func TestCaptureOnReplayAfterPartialCommit(t *testing.T) {
	c := newChain(t)
	c.ok()
	to := evmtest.NewEthPrivAcc().NibiruAddr
	send := func() []byte {
		return c.tx(500_000, banktypes.NewMsgSend(c.acc.NibiruAddr, to, sdk.NewCoins(unibi(5))))
	}
	c.ok(send())
	latest, err := c.db.Get([]byte("s/latest"))
	require.NoError(t, err)
	tip := c.LastCommitID()
	saved := &flatCopy{height: c.copy.height, stores: map[string]map[string][]byte{}}
	for name, records := range c.copy.stores {
		saved.stores[name] = maps.Clone(records)
	}

	c.ok(send())
	want, err := c.journal.At(3)
	require.NoError(t, err)

	require.NoError(t, c.db.Set([]byte("s/latest"), latest))
	require.NoError(t, c.db.Delete([]byte("s/3")))
	c.open()
	require.Equal(t, tip, c.LastCommitID())
	require.NoError(t, c.journal.Recover(tip, storetypes.CommitID{}, 2)) // drops height 3
	c.copy = saved
	require.Zero(t, c.finalize(c.last)[0].Code)
	c.commit()
	got, err := c.journal.At(3)
	require.NoError(t, err)
	require.Equal(t, want, got)
}
