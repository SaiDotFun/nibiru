package app

import (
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

// DistributionContract describes x-distribution for an upgrade. Staking,
// slashing and distribution must switch in the same block. It lives in the app
// because x/wasm/keeper's tests import the distribution keeper.
func (app *NibiruApp) DistributionContract() xcontract.Contract[xcontract.None] {
	key := app.kvStoreKeys()[distrtypes.StoreKey]
	return xcontract.Contract[xcontract.None]{
		Wasm:    &app.WasmKeeper,
		Role:    distrkeeper.ContractRole,
		Label:   "x-distribution",
		Creator: authtypes.NewModuleAddress("x-distribution-adapter"),
		Code:    distribution.ContractWasm(),
		Store:   key,
		// Every distribution record moves; the mapping fails on unknown keys.
		LegacyPrefixes: [][]byte{nil},
		Records: func(ctx sdk.Context, emit xcontract.Emit) error {
			return mapping.DistributionRecords(key, app.StakingKeeper.BondDenom(ctx))(ctx, emit)
		},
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
