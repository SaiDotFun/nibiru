//go:build pebbledb

package capture_test

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Run the same signed messages on two real applications, without a shadow copy.
type perpPair struct {
	iavl, flat *chain
	contract   string
}

// Reopen both databases and create new application instances with the
// original Wasm homes. The transaction signer retains its next sequence.
func (p *perpPair) open() {
	for _, c := range []*chain{p.iavl, p.flat} {
		t := c.t
		if c.db != nil {
			p.close(c)
		}
		db, err := dbm.NewPebbleDB("application", c.opts[flags.FlagHome].(string))
		require.NoError(t, err)
		opts := []func(*baseapp.BaseApp){baseapp.SetChainID(chainID)}
		if c == p.flat {
			store := multi.NewStore(db.DB(), log.NewNopLogger())
			opts = append(opts, func(a *baseapp.BaseApp) { a.SetCMS(store) })
		}
		c.db = db
		c.NibiruApp = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, c.opts, opts...)
	}
}

func (p *perpPair) close(c *chain) {
	if c == p.flat {
		require.NoError(c.t, c.CommitMultiStore().(*multi.Store).Close())
	}
	require.NoError(c.t, c.db.Close())
}

func newPerpPair(t testing.TB) *perpPair {
	dir := os.Getenv("SAI_WASM_DIR")
	if dir == "" {
		t.Skip("set SAI_WASM_DIR to the directory with oracle.wasm and perp.wasm from SaiDotFun/sai-perps wasm-contracts/v1.64.0")
	}
	vm, err := wasmvm.LibwasmvmBuildInfo()
	require.NoError(t, err)
	t.Logf("WasmVM %+v", vm)
	acc := evmtest.NewEthPrivAcc()
	node := func() *chain {
		return &chain{t: t, acc: acc, now: time.Unix(1800000000, 0).UTC(), opts: sims.AppOptionsMap{flags.FlagHome: t.TempDir()}}
	}
	p := &perpPair{iavl: node(), flat: node()}
	p.open()
	t.Cleanup(func() { p.close(p.flat) })
	t.Cleanup(func() { p.close(p.iavl) })
	c := p.iavl
	genesis := c.genesis()
	c.init(genesis)
	p.flat.valset = c.valset
	p.flat.init(genesis)
	p.setupBlock()
	owner := acc.NibiruAddr.String()
	deploy := func(label, init, expected string) string {
		code, err := os.ReadFile(filepath.Join(dir, label+".wasm"))
		require.NoError(t, err)
		require.Equal(t, expected, fmt.Sprintf("%x", sha256.Sum256(code)))
		var stored wasm.MsgStoreCodeResponse
		upload := &wasm.MsgStoreCode{Sender: owner, WASMByteCode: code}
		require.NoError(t, stored.Unmarshal(p.setupBlock(c.tx(90_000_000, upload))))
		var created wasm.MsgInstantiateContractResponse
		instantiate := &wasm.MsgInstantiateContract{
			Sender: owner, Admin: owner, CodeID: stored.CodeID, Label: label, Msg: []byte(init),
		}
		require.NoError(t, created.Unmarshal(p.setupBlock(c.tx(5_000_000, instantiate))))
		return created.Address
	}
	p.contract = deploy("oracle", fmt.Sprintf(`{"owner":%q,"expiration_time":3600}`, owner),
		"eb9c0c77934261d5c10346275b49e29102fcb4fc497ed0189770badf4e826e7d")
	p.setupBlock(c.tx(2_000_000, p.exec(`{"create_token":{"base":"nibi","permission_group":1}}`),
		p.exec(`{"set_price":{"token_id":1,"price_usd":"1"}}`)))
	p.contract = deploy("perp", fmt.Sprintf(`{"owner":%q,"oracle_address":%q}`, owner, p.contract),
		"e6606643da64be65d7b3c43ca984d9874743a69b4457db309fbb25a3cefe7330")
	p.setupBlock(c.tx(2_000_000, p.exec(`{"admin":{"update_collaterals":{"collaterals":{"TokenIndex(1)":{"name":"unibi","denom":"unibi","is_active":true}}}}}`)))
	return p
}

func (p *perpPair) exec(msg string, coins ...sdk.Coin) *wasm.MsgExecuteContract {
	return &wasm.MsgExecuteContract{
		Sender: p.iavl.acc.NibiruAddr.String(), Contract: p.contract,
		Msg: []byte(msg), Funds: sdk.NewCoins(coins...),
	}
}

func (p *perpPair) setupBlock(txs ...[]byte) []byte {
	t := p.iavl.t
	res, _ := p.block(txs...)
	p.sameState()
	if len(txs) == 0 {
		return nil
	}
	r := res.TxResults[0]
	require.Zero(t, r.Code, r.Log)
	var data sdk.TxMsgData
	require.NoError(t, data.Unmarshal(r.Data))
	require.NotEmpty(t, data.MsgResponses)
	return data.MsgResponses[0].Value
}

type cost struct {
	finalize, commit, query time.Duration
}

type pairCosts [2]cost // IAVL, flat

// Alternate the application that runs first. Timing slots stay in IAVL,
// flat order on both odd and even heights.
func (p *perpPair) each(height int64, visit func(int, *chain)) {
	nodes := [2]*chain{p.iavl, p.flat}
	for j := range nodes {
		i := (j + int(height)) % 2
		visit(i, nodes[i])
	}
}

func (p *perpPair) block(txs ...[]byte) (*abci.ResponseFinalizeBlock, pairCosts) {
	t := p.iavl.t
	// Staking persists the header, including the previous app hash. Both
	// backends must execute the same block, so IAVL replays flat's header.
	req := p.flat.nextRequest(time.Second, txs...)
	p.iavl.now = p.flat.now
	ctx := t.Context()
	var costs pairCosts
	var results [2]*abci.ResponseFinalizeBlock
	var commits [2]*abci.ResponseCommit
	p.each(req.Height, func(i int, c *chain) {
		server := c.ABCIServer()
		start := time.Now()
		res, err := server.FinalizeBlock(ctx, req)
		mid := time.Now()
		if err != nil {
			t.Fatal(err)
		}
		commits[i], err = server.Commit(ctx, &abci.RequestCommit{})
		costs[i].commit = time.Since(mid)
		costs[i].finalize = mid.Sub(start)
		require.NoError(t, err)
		require.Equal(t, res.AppHash, c.LastCommitID().Hash)
		// Distinct commitments are expected. Compare every other response field.
		res.AppHash = nil
		results[i] = res
	})
	require.Equal(t, results[0], results[1])
	require.Equal(t, commits[0], commits[1])
	require.Len(t, results[0].TxResults, len(txs))
	return results[0], costs
}

// Read the full IAVL map in store order and construct a flat commitment from
// those bytes alone. Compare every record, including new and deleted keys.
func (p *perpPair) sameState() {
	t := p.iavl.t
	height := p.iavl.LastBlockHeight()
	require.Equal(t, height, p.flat.LastBlockHeight())
	info, err := p.iavl.CommitMultiStore().GetCommitInfo(height)
	require.NoError(t, err)
	flatInfo, err := p.flat.CommitMultiStore().GetCommitInfo(height)
	require.NoError(t, err)
	require.Len(t, flatInfo.StoreInfos, len(info.StoreInfos))
	require.NotEmpty(t, info.StoreInfos)
	old := p.iavl.source()
	fresh := p.flat.CommitMultiStore().(*multi.Store)
	records := 0
	for i, store := range info.StoreInfos {
		name := store.Name
		require.Equal(t, name, flatInfo.StoreInfos[i].Name)
		builder := lthash.NewBuilder(name)
		a := old.GetKVStore(old.StoreKeysByName()[name]).Iterator(nil, nil)
		b := fresh.GetKVStore(fresh.StoreKeysByName()[name]).Iterator(nil, nil)
		for ; a.Valid() && b.Valid(); a.Next() {
			records++
			require.NoError(t, builder.Add(a.Key(), a.Value()))
			if !bytes.Equal(a.Key(), b.Key()) || !bytes.Equal(a.Value(), b.Value()) {
				t.Errorf("height %d store %s IAVL key %x flat key %x differ", height, name, a.Key(), b.Key())
			}
			b.Next()
		}
		if a.Valid() != b.Valid() {
			t.Errorf("height %d store %s different record counts", height, name)
		}
		require.NoError(t, a.Close())
		require.NoError(t, b.Close())
		sum := builder.Summary()
		digest := sum.Checksum()
		require.Equal(t, digest[:], flatInfo.StoreInfos[i].CommitId.Hash, name)
	}
	require.Equal(t, flatInfo.CommitID(), p.flat.LastCommitID())
	t.Logf("height=%d stores=%d records=%d flat=%x", height, len(info.StoreInfos), records, flatInfo.Hash())
}

func (p *perpPair) query(height int64, msg, expected string, timings *pairCosts) {
	t := p.iavl.t
	data, err := (&wasm.QuerySmartContractStateRequest{Address: p.contract, QueryData: []byte(msg)}).Marshal()
	require.NoError(t, err)
	req := abci.RequestQuery{Path: "/cosmwasm.wasm.v1.Query/SmartContractState", Data: data, Height: height}
	ctx := t.Context()
	var responses [2]*abci.ResponseQuery
	p.each(p.flat.LastBlockHeight(), func(i int, c *chain) {
		server := c.ABCIServer()
		start := time.Now()
		res, err := server.Query(ctx, &req)
		timings[i].query = time.Since(start)
		require.NoError(t, err)
		require.Zero(t, res.Code, res.Log)
		responses[i] = res
	})
	require.Equal(t, responses[0], responses[1])
	var result wasm.QuerySmartContractStateResponse
	require.NoError(t, result.Unmarshal(responses[0].Value))
	require.JSONEq(t, expected, string(result.Data))
}

func (p *perpPair) balanceQuery() string {
	return fmt.Sprintf(`{"get_user_deposit":{"user":%q,"collateral_index":1}}`, p.iavl.acc.NibiruAddr.String())
}

func TestPerpWasmStorage(t *testing.T) {
	p := newPerpPair(t)
	deposit := p.exec(`{"deposit":{"collateral_index":"TokenIndex(1)","amount":"1000"}}`, unibi(1000))
	withdraw := p.exec(`{"withdraw":{"collateral_index":"TokenIndex(1)","amount":"200","to_evm":false}}`)
	fail := p.exec(`{"withdraw":{"collateral_index":"TokenIndex(1)","amount":"999999999999","to_evm":false}}`)
	c := p.iavl
	for i := range 3 {
		// The third transaction must discard the deposit when its withdrawal fails.
		res, _ := p.block(c.tx(2_000_000, deposit), c.tx(2_000_000, withdraw), c.tx(2_000_000, deposit, fail))
		require.Zero(t, res.TxResults[0].Code, res.TxResults[0].Log)
		require.Zero(t, res.TxResults[1].Code, res.TxResults[1].Log)
		require.NotZero(t, res.TxResults[2].Code)
		require.Contains(t, res.TxResults[2].Log, "message index: 1: insufficient deposit balance")
		if i == 1 {
			a, b := p.iavl.LastCommitID(), p.flat.LastCommitID()
			p.open()
			require.Equal(t, a, p.iavl.LastCommitID())
			require.Equal(t, b, p.flat.LastCommitID())
		}
		p.sameState()
		expected := (i + 1) * 800
		p.query(0, p.balanceQuery(), fmt.Sprintf(`"%d"`, expected), &pairCosts{})
		p.query(c.LastBlockHeight()-1, p.balanceQuery(), fmt.Sprintf(`"%d"`, expected-800), &pairCosts{})
		list := fmt.Sprintf(`{"list_user_deposits":{"user":%q}}`, c.acc.NibiruAddr.String())
		p.query(0, list, fmt.Sprintf(`[{"amount":"%d","collateral_index":"TokenIndex(1)","trading_credits":null}]`, expected), &pairCosts{})
		contract := sdk.MustAccAddressFromBech32(p.contract)
		require.Equal(t, int64(expected), c.BankKeeper.GetBalance(c.checkCtx(), contract, "unibi").Amount.Int64())
		t.Logf("height=%d gas deposit=%d withdraw=%d failed=%d", c.LastBlockHeight(),
			res.TxResults[0].GasUsed, res.TxResults[1].GasUsed, res.TxResults[2].GasUsed)
	}
}

// BenchmarkPerpWasmDeposit alternates the first application in each pair.
// Report wall time inside ABCI only, excluding signing and assertions.
// Run with -benchtime=200x for a fixed number of blocks per application.
func BenchmarkPerpWasmDeposit(b *testing.B) {
	p := newPerpPair(b)
	deposit := p.exec(`{"deposit":{"collateral_index":"TokenIndex(1)","amount":"1000"}}`, unibi(1000))
	query := p.balanceQuery()
	count := 0
	sample := func() pairCosts {
		count++
		res, costs := p.block(p.iavl.tx(2_000_000, deposit))
		require.Zero(b, res.TxResults[0].Code, res.TxResults[0].Log)
		p.query(0, query, fmt.Sprintf(`"%d"`, count*1000), &costs)
		return costs
	}
	for range 16 {
		sample()
	}
	var samples []pairCosts
	for b.Loop() {
		samples = append(samples, sample())
	}
	p.sameState()
	b.ReportMetric(0, "ns/op")
	for i, name := range []string{"iavl", "flat"} {
		report := func(op string, extract func(cost) time.Duration) {
			values := make([]time.Duration, len(samples))
			for j, pair := range samples {
				values[j] = extract(pair[i])
			}
			slices.Sort(values)
			for _, q := range []int{50, 95} {
				v := values[(len(values)*q-1)/100]
				b.ReportMetric(float64(v)/1e3, fmt.Sprintf("%s-%s-p%d-us", name, op, q))
			}
		}
		report("finalize", func(c cost) time.Duration { return c.finalize })
		report("commit", func(c cost) time.Duration { return c.commit })
		report("block", func(c cost) time.Duration { return c.finalize + c.commit })
		report("query", func(c cost) time.Duration { return c.query })
	}
}
