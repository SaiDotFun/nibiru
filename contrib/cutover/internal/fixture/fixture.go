package fixture

import (
	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// New creates two committed heights with different data in an in-memory multistore.
func New(db *dbm.MemDB) (*rootmulti.Store, error) {
	source := rootmulti.NewStore(db, log.NewNopLogger())
	bank := types.NewKVStoreKey("bank")
	wasm := types.NewKVStoreKey("wasm")
	empty := types.NewKVStoreKey("empty")
	for _, key := range []*types.KVStoreKey{bank, wasm, empty} {
		source.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	if err := source.LoadLatestVersion(); err != nil {
		return nil, err
	}

	bankStore := source.GetKVStore(bank)
	wasmStore := source.GetKVStore(wasm)
	bankStore.Set([]byte{0xff}, []byte{0x00, 0xff, '\n'})
	bankStore.Set([]byte{0x00, 0xff}, []byte{0xff, 0x00})
	wasmStore.Set([]byte{0x80}, []byte{})
	source.Commit()

	bankStore.Delete([]byte{0xff})
	bankStore.Set([]byte{0x00, 0xff}, []byte("updated"))
	wasmStore.Set([]byte{0x01}, []byte("added"))
	source.Commit()
	return source, nil
}
