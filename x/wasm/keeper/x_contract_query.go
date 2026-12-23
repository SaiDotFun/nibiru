package keeper

import (
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// XQueryRouter sends a system contract's custom queries to the querier for
// its role. A role without a querier is denied. Contracts without a role
// keep the next handler's custom querier.
type XQueryRouter struct {
	next   WasmVMQueryHandler
	keeper *Keeper
	roles  map[string]CustomQuerier
}

// NewXQueryRouter returns a query handler decorator for WithQueryHandlerDecorator.
func NewXQueryRouter(k *Keeper, roles map[string]CustomQuerier) func(WasmVMQueryHandler) WasmVMQueryHandler {
	return func(next WasmVMQueryHandler) WasmVMQueryHandler {
		return XQueryRouter{next, k, roles}
	}
}

func (r XQueryRouter) HandleQuery(ctx sdk.Context, caller sdk.AccAddress, request wvm.QueryRequest) ([]byte, error) {
	if request.Custom == nil {
		return r.next.HandleQuery(ctx, caller, request)
	}
	role := r.keeper.xRoleNoGas(ctx, caller)
	if role == "" {
		return r.next.HandleQuery(ctx, caller, request)
	}
	query, ok := r.roles[role]
	if !ok {
		return nil, wvm.UnsupportedRequest{Kind: "custom query for " + role}
	}
	return query(ctx, request.Custom)
}
