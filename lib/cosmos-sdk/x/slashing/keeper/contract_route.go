package keeper

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
)

// contractRoute sends messages and queries to the x-slashing contract's
// servers once it is active. It sits behind a pointer made in NewKeeper, so
// the copy that depinject registered as the module's server sees it.
type contractRoute struct {
	active  func(sdk.Context) bool
	msgs    types.MsgServer
	queries types.QueryServer
}

// RouteToContract makes Unjail, UpdateParams and the queries use the given
// servers whenever active reports true. Until then the native code runs.
func (k Keeper) RouteToContract(active func(sdk.Context) bool, msgs types.MsgServer, queries types.QueryServer) {
	*k.contract = contractRoute{active, msgs, queries}
}

func (k Keeper) routed(ctx sdk.Context) (contractRoute, bool) {
	r := *k.contract
	return r, r.active != nil && r.active(ctx)
}
