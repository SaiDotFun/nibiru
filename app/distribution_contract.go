package app

import (
	"encoding/json"
	"fmt"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// DistributionContract describes x-distribution for an upgrade. It lives in
// the app because x/wasm/keeper's tests import the distribution keeper.
// The single records config, params and pool also go into the instantiate
// message, which the contract requires; the record import checks that the
// contract stored the same bytes.
func (app *NibiruApp) DistributionContract() xcontract.Contract[xcontract.None] {
	key := app.kvStoreKeys()[distrtypes.StoreKey]
	records := func(ctx sdk.Context, emit xcontract.Emit) error {
		return mapping.DistributionRecords(key, app.StakingKeeper.BondDenom(ctx))(ctx, emit)
	}
	return xcontract.Contract[xcontract.None]{
		Wasm:    &app.WasmKeeper,
		Role:    distrkeeper.ContractRole,
		Label:   "x-distribution",
		Creator: authtypes.NewModuleAddress("x-distribution-adapter"),
		Code:    distribution.ContractWasm(),
		Store:   key,
		// Every distribution record moves; m16's mapping fails on unknown keys.
		LegacyPrefixes: [][]byte{nil},
		Instantiate: func(ctx sdk.Context) (map[string]any, error) {
			fields := map[string]any{}
			err := records(ctx, func(key, value []byte) error {
				if name := string(key); name == "config" || name == "params" || name == "pool" {
					if name == "pool" {
						name = "community_pool"
					}
					fields[name] = json.RawMessage(value)
				}
				return nil
			})
			return fields, err
		},
		Records: records,
	}
}

// ActivateDistributionContract moves x/distribution into its contract and
// grants it the distribution module account's sends.
func (app *NibiruApp) ActivateDistributionContract(ctx sdk.Context) error {
	cache, commit := ctx.CacheContext()
	if err := app.DistributionContract().Activate(cache); err != nil {
		return err
	}
	grant := wasmkeeper.XGrant{Module: distrtypes.ModuleName, SendFromModule: true, SendFromCaller: true}
	if err := app.WasmKeeper.SetXGrant(cache, distrkeeper.ContractRole, grant); err != nil {
		return fmt.Errorf("grant x-distribution: %w", err)
	}
	commit()
	return nil
}
