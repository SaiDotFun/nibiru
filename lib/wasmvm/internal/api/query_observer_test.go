//go:build cgo && wasmbench

package api_test

import (
	"encoding/json"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/internal/api"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper/wasmbench"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func TestExternalQueryCounts(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	addr := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	plugins := keeper.QueryPlugins{Bank: keeper.BankQuerier(chain.BankKeeper), Wasm: keeper.WasmQuerier(chain.WasmKeeper)}
	handler := keeper.NewQueryHandler(ctx, plugins, addr, wasmtypes.NewDefaultWasmGasRegister())

	for _, tc := range []struct {
		kind string
		req  string
	}{
		{"invalid", `{"wasm":{"smart":42}}`},
		{"bank", fmt.Sprintf(`{ "bank": {"balance":{"address":%q,"denom":"unibi"}}, "wasm":{"smart":{"contract_addr":"invalid","msg":"e30="}}}`, addr.String())},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			counts := wasmbench.Counts{Enabled: true}
			cb, finish := counts.Before(wasmbench.Call{EntryPoint: "query", Message: []byte("{}")}, wasmbench.Callbacks{Querier: handler})
			response, _, err := api.QueryExternalForTest(cb.Querier, []byte(tc.req), 1_000_000_000_000_000)
			require.NoError(t, err)
			finish([]byte("{}"), 0, nil)
			metrics := counts.Totals()
			require.EqualValues(t, 1, metrics["query_calls"])
			require.EqualValues(t, 1, metrics["query_"+tc.kind+"_calls"])
			require.Zero(t, metrics["query_smart_calls"])
			require.EqualValues(t, len(tc.req), metrics["query_"+tc.kind+"_request_bytes"])
			require.EqualValues(t, len(response), metrics["query_"+tc.kind+"_response_bytes"])
			require.EqualValues(t, 2, metrics["querier_gas_meter_reads"])

			var decoded wvm.QuerierResult
			require.NoError(t, json.Unmarshal(response, &decoded))
			if tc.kind == "invalid" {
				require.NotNil(t, decoded.Err)
				require.NotNil(t, decoded.Err.InvalidRequest)
				require.Equal(t, tc.req, string(decoded.Err.InvalidRequest.Request))
			} else {
				require.NotNil(t, decoded.Ok)
				var balance wvm.BalanceResponse
				require.NoError(t, json.Unmarshal(decoded.Ok.Ok, &balance))
				require.Equal(t, "unibi", balance.Amount.Denom)
			}
		})
	}
}
