//go:build wasmbench

package wasmvm

import "github.com/NibiruChain/nibiru/v2/lib/wasmvm/internal/api"

type (
	StoreReplayOp       = api.StoreReplayOp
	StoreReplayKind     = api.StoreReplayKind
	PreparedStoreReplay = api.PreparedStoreReplay
)

const (
	ReplayGet    = api.ReplayGet
	ReplaySet    = api.ReplaySet
	ReplayDelete = api.ReplayDelete
	ReplayScan   = api.ReplayScan
	ReplayNext   = api.ReplayNext
	ReplayKinds  = api.ReplayKinds
)

func StoreReplayAvailable() bool {
	return api.StoreReplayAvailable()
}

func ReplayStoreCall(store KVStore, gas GasMeter, limit uint64, replay PreparedStoreReplay,
	verify bool, times *[ReplayKinds]uint64, resume func() bool,
) (uint64, uint64, error) {
	return api.ReplayStoreCall(store, gas, limit, replay, verify, times, resume)
}
