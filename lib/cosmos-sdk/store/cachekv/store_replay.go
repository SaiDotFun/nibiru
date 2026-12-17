//go:build wasmbench

package cachekv

import "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"

// ReplayParent exposes the cache topology to the trace replay benchmark.
func (store *Store) ReplayParent() types.KVStore {
	return store.parent
}
