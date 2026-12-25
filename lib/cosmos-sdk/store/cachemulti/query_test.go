package cachemulti

import (
	"fmt"
	"testing"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/mem"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// The SDK branches every store, even for a Wasm query that only touches one.
func BenchmarkBranchOneStore(b *testing.B) {
	for _, count := range []int{1, 28} {
		b.Run(fmt.Sprintf("mounted%d", count), func(b *testing.B) {
			stores := make(map[types.StoreKey]types.CacheWrapper, count)
			wasm := types.NewKVStoreKey("wasm")
			kv := mem.NewStore()
			record := []byte("contract")
			kv.Set(record, []byte("value"))
			stores[wasm] = kv
			for i := 1; i < count; i++ {
				stores[types.NewKVStoreKey(fmt.Sprint(i))] = mem.NewStore()
			}
			root := mem.NewStore()
			b.ReportAllocs()
			for b.Loop() {
				branch := NewFromKVStore(root, stores, nil, nil, nil)
				if branch.GetKVStore(wasm).Get(record) == nil {
					b.Fatal("missing value")
				}
			}
		})
	}
}
