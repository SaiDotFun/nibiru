package keeper

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
)

// contractRoute sends the evidence queries to the x-slashing contract once it
// is active. It sits behind a pointer made in NewKeeper, so the copy that
// depinject registered as the module's query server sees it.
type contractRoute struct {
	active  func(sdk.Context) bool
	queries types.QueryServer
}

// RouteToContract makes Evidence and AllEvidence use queries whenever active
// reports true. Until then the native code runs.
func (k Keeper) RouteToContract(active func(sdk.Context) bool, queries types.QueryServer) {
	*k.contract = contractRoute{active, queries}
}

func (k Keeper) routed(ctx sdk.Context) (types.QueryServer, bool) {
	r := *k.contract
	return r.queries, r.active != nil && r.active(ctx)
}
