package keeper

import (
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestResponseCases runs the cases that the Rust contract test harness
// (nibiru_std::multi_test) also runs, so the two cannot drift apart unnoticed.
func TestResponseCases(t *testing.T) {
	bz, err := os.ReadFile("../../../lib/nibiru-std/testdata/wasm_response_cases.json")
	require.NoError(t, err)
	var cases struct {
		Events []struct {
			Name           string
			Path           string
			Type           string
			Attributes     [][2]string
			Error          string
			WantType       string      `json:"want_type"`
			WantAttributes [][2]string `json:"want_attributes"`
		}
		RedactedErrors []struct {
			Failure string
			Error   string
		} `json:"redacted_errors"`
	}
	require.NoError(t, json.Unmarshal(bz, &cases))
	require.NotEmpty(t, cases.Events)
	require.NotEmpty(t, cases.RedactedErrors)

	contract := RandomAccountAddress(t)
	for _, tc := range cases.Events {
		t.Run(tc.Name, func(t *testing.T) {
			var attrs []wvm.EventAttribute
			for _, kv := range tc.Attributes {
				attrs = append(attrs, wvm.EventAttribute{Key: kv[0], Value: kv[1]})
			}

			var got sdk.Events
			var err error
			wantType := types.WasmModuleEventType
			if tc.Path == "root" {
				got, err = newWasmModuleEvent(attrs, contract)
			} else {
				require.Equal(t, "custom", tc.Path)
				wantType = types.CustomContractEventPrefix + tc.WantType
				got, err = newCustomEvents(wvm.Events{{Type: tc.Type, Attributes: attrs}}, contract)
			}
			if tc.Error != "" {
				require.ErrorIs(t, err, types.ErrInvalidEvent)
				require.EqualError(t, err, tc.Error+": "+types.ErrInvalidEvent.Error())
				return
			}
			require.NoError(t, err)

			want := []sdk.Attribute{
				sdk.NewAttribute(types.AttributeKeyContractAddr, contract.String()),
			}
			for _, kv := range tc.WantAttributes {
				want = append(want, sdk.NewAttribute(kv[0], kv[1]))
			}
			require.Equal(t, sdk.Events{sdk.NewEvent(wantType, want...)}, got)
		})
	}

	failures := map[string]error{
		"instantiate":      types.ErrInstantiateFailed,
		"execute":          types.ErrExecuteFailed,
		"query":            types.ErrQueryFailed,
		"migrate":          types.ErrMigrationFailed,
		"event":            types.ErrInvalidEvent,
		"missing contract": types.ErrNoSuchContractFn(contract.String()),
	}
	for _, tc := range cases.RedactedErrors {
		t.Run("redacted "+tc.Failure, func(t *testing.T) {
			require.Contains(t, failures, tc.Failure)
			err := sdkioerrors.Wrap(failures[tc.Failure], "detail")
			require.EqualError(t, redactError(err), tc.Error)
		})
	}
}
