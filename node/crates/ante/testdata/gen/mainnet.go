package main

import (
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"slices"
	"strings"

	dbm "github.com/cometbft/cometbft-db"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachemulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/dbadapter"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// realTx is a transaction from a live chain and the records read so far. A
// nil record is known to be absent.
type realTx struct {
	Height   int64              `json:"height"`
	Index    int                `json:"index"`     // in the block
	EthIndex uint64             `json:"eth_index"` // among its Ethereum transactions
	MaxGas   int64              `json:"max_gas"`
	Proposer []byte             `json:"proposer"` // base64
	Tx       []byte             `json:"tx"`       // base64
	State    map[string]*string `json:"state"`
}

// recorder is a store that lists the keys read from it that are not known.
type recorder struct {
	dbadapter.Store
	name    string
	known   map[string]*string
	missing *[]string // nil while nothing is recorded
}

func (r recorder) note(key []byte) {
	if strings.HasPrefix(r.name, "transient") {
		return // empty at the start of each block, and not part of the state
	}
	id := r.name + "/" + hex.EncodeToString(key)
	if _, ok := r.known[id]; !ok && *r.missing != nil && !slices.Contains(*r.missing, id) {
		*r.missing = append(*r.missing, id)
	}
}

func (r recorder) Get(key []byte) []byte {
	r.note(key)
	return r.Store.Get(key)
}

func (r recorder) Has(key []byte) bool {
	r.note(key)
	return r.Store.Has(key)
}

func (r recorder) Iterator(start, end []byte) storetypes.Iterator {
	r.refuse(start)
	return r.Store.Iterator(start, end)
}

func (r recorder) ReverseIterator(start, end []byte) storetypes.Iterator {
	r.refuse(start)
	return r.Store.ReverseIterator(start, end)
}

func (r recorder) refuse(start []byte) {
	if *r.missing != nil {
		panic(fmt.Sprintf("the ante handler iterates over %s from %x", r.name, start))
	}
}

// replay runs each transaction on the records in the file and nothing else.
// It returns the keys that each one read and the file does not have. The
// result counts only when there are none.
func (g *gen) replay(path string) [][]string {
	var txs []realTx
	if err := json.Unmarshal(must(os.ReadFile(path)), &txs); err != nil {
		panic(err)
	}
	g.initial = map[string]string{}
	all := make([][]string, len(txs))
	for i, t := range txs {
		var missing []string
		stores := map[storetypes.StoreKey]storetypes.CacheWrapper{}
		for _, key := range g.chain.GetStoreKeys() {
			stores[key] = recorder{dbadapter.Store{DB: dbm.NewMemDB()}, key.Name(), t.State, &missing}
		}
		cms := cachemulti.NewStore(dbm.NewMemDB(), stores, nil, nil, nil)
		base := g.ctx.WithMultiStore(cms).WithChainID(mainnet).WithBlockHeight(t.Height).WithProposer(t.Proposer).
			WithEventManager(sdk.NewEventManager()).WithIsCheckTx(false).WithMinGasPrices(nil).
			WithConsensusParams(&tmproto.ConsensusParams{Block: &tmproto.BlockParams{MaxGas: t.MaxGas}}).
			WithBlockGasMeter(storetypes.NewInfiniteGasMeter())
		if t.MaxGas > 0 {
			base = base.WithBlockGasMeter(storetypes.NewGasMeter(uint64(t.MaxGas)))
		}
		for id, value := range t.State {
			if value != nil {
				name, key, _ := strings.Cut(id, "/")
				stores[storeKey(g.chain, name)].(recorder).Store.Set(must(hex.DecodeString(key)), must(hex.DecodeString(*value)))
			}
		}
		g.chain.UpgradeKeeper.EnableMessageValidation(base.WithBlockHeight(1))
		g.chain.EvmKeeper.EvmState.BlockTxIndex.Set(base, t.EthIndex)
		before := g.dump(base)
		v := vector{
			Name: fmt.Sprintf("block %d tx %d", t.Height, t.Index), Mode: "deliver", ChainID: mainnet, Height: t.Height,
			LastCommitted: t.Height, BlockMaxGas: t.MaxGas, EthTxIndex: t.EthIndex, Tx: hex.EncodeToString(t.Tx),
			Setup: diff(g.initial, before), MinGasPrices: [][2]string{}, Pool: []slot{}, Events: []event{},
		}
		missing = []string{}
		// dump has read this one already, so the handler gets it from a cache.
		stores[storeKey(g.chain, "wasm")].(recorder).note(wasm.TXCounterPrefix)
		g.run(base, t.Tx, v, evm.NewMempool(8), before, &missing)
		all[i] = missing
	}
	return all
}
