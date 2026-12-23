package memstore

import (
	"encoding/json"
	"math/rand"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/gaskv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/prefix"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const vectorsPath = "../rust-host/testdata/storage.json"

type op struct {
	Kind    string `json:"kind"`
	A       []byte `json:"a"` // key, or start of a scan
	B       []byte `json:"b"` // value, or end of a scan
	Reverse bool   `json:"reverse,omitempty"`
	// Rows are what get or a whole scan returns. Gas has one entry for each
	// charge: one, or for a scan the open and then each step.
	Rows [][2][]byte `json:"rows"`
	Gas  []uint64    `json:"gas"`
}

type vector struct {
	Seed      int64 `json:"seed"`
	PrefixLen int   `json:"prefix_len"`
	Ops       []op  `json:"ops"`
}

// randomVector runs random operations on the store stack that a contract sees:
// gas metering over a contract prefix over a cache.
func randomVector(seed int64) vector {
	rng := rand.New(rand.NewSource(seed))
	pre := make([]byte, 1+rng.Intn(40))
	rng.Read(pre)
	meter := types.NewInfiniteGasMeter()
	store := prefix.NewStore(gaskv.NewStore(cachekv.NewStore(newKV()), meter, types.KVGasConfig()), pre)
	charged := func(run func()) uint64 {
		before := meter.GasConsumed()
		run()
		return meter.GasConsumed() - before
	}
	random := func(most int) []byte {
		b := make([]byte, 1+rng.Intn(most))
		for i := range b {
			b[i] = byte(rng.Intn(6)) * 51 // reaches 0x00 and 0xff
		}
		return b
	}
	v := vector{Seed: seed, PrefixLen: len(pre)}
	for range 150 {
		o := op{A: random(3)}
		switch rng.Intn(5) {
		case 0, 1:
			o.Kind, o.B = "set", random(40)
			o.Gas = []uint64{charged(func() { store.Set(o.A, o.B) })}
		case 2:
			o.Kind = "remove"
			o.Gas = []uint64{charged(func() { store.Delete(o.A) })}
		case 3:
			o.Kind = "get"
			var value []byte
			o.Gas = []uint64{charged(func() { value = store.Get(o.A) })}
			if value != nil {
				o.Rows = [][2][]byte{{o.A, value}}
			}
		case 4:
			o.Kind, o.B, o.Reverse = "scan", random(3), rng.Intn(2) == 0
			if rng.Intn(4) == 0 {
				o.A = nil
			}
			if rng.Intn(4) == 0 {
				o.B = nil
			}
			var it types.Iterator
			o.Gas = []uint64{charged(func() {
				if o.Reverse {
					it = store.ReverseIterator(o.A, o.B)
				} else {
					it = store.Iterator(o.A, o.B)
				}
			})}
			for it.Valid() {
				o.Rows = append(o.Rows, [2][]byte{it.Key(), it.Value()})
				o.Gas = append(o.Gas, charged(it.Next))
			}
			it.Close()
		}
		v.Ops = append(v.Ops, o)
	}
	return v
}

// TestStorageVectors checks the vectors that the Rust host replays. Write them
// again with UPDATE_VECTORS=1.
func TestStorageVectors(t *testing.T) {
	var vectors []vector
	for seed := range int64(20) {
		vectors = append(vectors, randomVector(seed))
	}
	want, err := json.Marshal(vectors)
	require.NoError(t, err)
	if os.Getenv("UPDATE_VECTORS") == "1" {
		require.NoError(t, os.MkdirAll("../rust-host/testdata", 0o755))
		require.NoError(t, os.WriteFile(vectorsPath, want, 0o644))
	}
	got, err := os.ReadFile(vectorsPath)
	require.NoError(t, err)
	require.True(t, string(want) == string(got), "%s is out of date", vectorsPath)
}
