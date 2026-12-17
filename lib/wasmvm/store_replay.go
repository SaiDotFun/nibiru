//go:build wasmbench

package wasmvm

import "github.com/NibiruChain/nibiru/v2/lib/wasmvm/internal/api"

type StoreReplayOp = api.StoreReplayOp
type StoreReplayKind = api.StoreReplayKind
type PreparedStoreReplay = api.PreparedStoreReplay
type StoreReplayCall = api.StoreReplayCall

const (
	ReplayGet    = api.ReplayGet
	ReplaySet    = api.ReplaySet
	ReplayDelete = api.ReplayDelete
	ReplayScan   = api.ReplayScan
	ReplayNext   = api.ReplayNext
	ReplayKinds  = api.ReplayKinds
)

func PrepareStoreReplay(ops []StoreReplayOp) PreparedStoreReplay {
	return api.PrepareStoreReplay(ops)
}

func NewStoreReplayCall(store KVStore, gas GasMeter) *StoreReplayCall {
	return api.NewStoreReplayCall(store, gas)
}
