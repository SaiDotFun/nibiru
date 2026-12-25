package baseapp

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

type state struct {
	ms      sdk.CacheMultiStore
	ctx     sdk.Context
	readErr cachekv.ReadError
}

// CacheMultiStore calls and returns a CacheMultiStore on the state's underling
// CacheMultiStore.
func (st *state) CacheMultiStore() sdk.CacheMultiStore {
	return st.ms.CacheMultiStore()
}

// Context returns the Context of the state.
func (st *state) Context() sdk.Context {
	return st.ctx
}
