package keeper

import (
	"encoding/json"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// XQueryRouter answers {"x_contract": {"role": ...}} for any system contract,
// with the role's address as a JSON string, or null when the role has none.
// It sends a system contract's other custom queries to the querier for its
// role; a role without a querier is denied. Contracts without a role keep
// the next handler's custom querier.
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
	var probe map[string]json.RawMessage
	if json.Unmarshal(request.Custom, &probe) == nil && len(probe) == 1 && probe["x_contract"] != nil {
		var q struct {
			Role string `json:"role"`
		}
		if err := json.Unmarshal(probe["x_contract"], &q); err != nil {
			return nil, err
		}
		addr, ok := r.keeper.XContract(ctx, q.Role)
		if !ok {
			return []byte("null"), nil
		}
		return json.Marshal(addr.String())
	}
	query, ok := r.roles[role]
	if !ok {
		return nil, wvm.UnsupportedRequest{Kind: "custom query for " + role}
	}
	return query(ctx, request.Custom)
}
