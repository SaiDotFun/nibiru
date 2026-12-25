package keeper

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
)

// ContractRoute answers for the module once the x-slashing contract is active.
type ContractRoute interface {
	Active(ctx sdk.Context) bool
	ExportGenesis(ctx sdk.Context) (*types.GenesisState, error)
	types.QueryServer
}

// RouteToContract sets the route for every copy of the keeper.
func (k Keeper) RouteToContract(route ContractRoute) { *k.route = route }

// Routed returns the route while the contract is active.
func (k Keeper) Routed(ctx sdk.Context) (ContractRoute, bool) {
	route := *k.route
	return route, route != nil && route.Active(ctx)
}
