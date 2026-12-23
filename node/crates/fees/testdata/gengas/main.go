// Command gengas writes gas.json: random operations on the Go gaskv store and
// the total gas after each. Run from the repo root:
//
//	go run ./node/crates/fees/testdata/gengas > node/crates/fees/testdata/gas.json
package main

import (
	"encoding/hex"
	"encoding/json"
	"math/rand"
	"os"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/dbadapter"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/gaskv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type op struct {
	Store   string  `json:"store"`
	Op      string  `json:"op"`
	Key     string  `json:"key"`
	Value   string  `json:"value"`
	End     *string `json:"end"`
	Reverse bool    `json:"reverse"`
	// Take is how many rows a scan reads; -1 reads until the end.
	Take int    `json:"take"`
	Rows int    `json:"rows"`
	Gas  uint64 `json:"gas"`
}

func main() {
	rng := rand.New(rand.NewSource(4))
	meter := types.NewInfiniteGasMeter()
	stores := map[string]*gaskv.Store{
		"wasm":             gaskv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()}, meter, types.KVGasConfig()),
		"transient_params": gaskv.NewStore(dbadapter.Store{DB: dbm.NewMemDB()}, meter, types.TransientGasConfig()),
	}
	// Few distinct keys, so operations hit both present and absent ones.
	key := func() []byte {
		out := make([]byte, 1+rng.Intn(3))
		for i := range out {
			out[i] = byte(rng.Intn(3))
		}
		return out
	}

	var ops []op
	for range 900 {
		name := []string{"wasm", "transient_params"}[rng.Intn(2)]
		store, k := stores[name], key()
		o := op{Store: name, Key: hex.EncodeToString(k)}
		switch rng.Intn(6) {
		case 0, 1:
			value := make([]byte, rng.Intn(20))
			rng.Read(value)
			o.Op, o.Value = "set", hex.EncodeToString(value)
			store.Set(k, value)
		case 2:
			o.Op = "get"
			store.Get(k)
		case 3:
			o.Op = "has"
			store.Has(k)
		case 4:
			o.Op = "delete"
			store.Delete(k)
		case 5:
			o.Op, o.Take, o.Reverse = "scan", rng.Intn(5)-1, rng.Intn(2) == 0
			var end []byte
			switch rng.Intn(3) {
			case 0: // exactly one key
				end = append(append([]byte{}, k...), 0)
			case 1:
				end = key()
			}
			if end != nil {
				text := hex.EncodeToString(end)
				o.End = &text
			}
			open := store.Iterator
			if o.Reverse {
				open = store.ReverseIterator
			}
			it := open(k, end)
			for ; it.Valid() && o.Rows != o.Take; it.Next() {
				o.Rows++
				if o.Rows == o.Take {
					break
				}
			}
			_ = it.Close()
		}
		o.Gas = meter.GasConsumed()
		ops = append(ops, o)
	}
	if err := json.NewEncoder(os.Stdout).Encode(ops); err != nil {
		panic(err)
	}
}
