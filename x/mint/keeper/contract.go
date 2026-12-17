package keeper

import (
	"encoding/json"
	"fmt"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const contractGasLimit uint64 = 3_000_000

// Namespaces 0, 1, and 2 hold legacy mint state.
var contractAddressKey = []byte{3}

type ContractRuntime interface {
	QueryRaw(sdk.Context, sdk.AccAddress, []byte) []byte
	QuerySmart(sdk.Context, sdk.AccAddress, []byte) ([]byte, error)
	QuerySmartBounded(sdk.Context, sdk.AccAddress, []byte, uint64) ([]byte, uint64, error)
	Execute(sdk.Context, sdk.AccAddress, sdk.AccAddress, []byte, sdk.Coins) ([]byte, error)
}

func ContractSender() sdk.AccAddress { return authtypes.NewModuleAddress("x-mint-adapter") }

func (k *Keeper) BindWasm(runtime ContractRuntime) { *k.wasm = runtime }

func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	addr := ctx.KVStore(k.storeKey).Get(contractAddressKey)
	if len(addr) == 0 {
		return nil, false
	}
	if len(addr) != wasmtypes.ContractAddrLen {
		panic("invalid x/mint contract address marker")
	}
	return sdk.AccAddress(addr), true
}

type contractState struct {
	Params        contractParams `json:"params"`
	Period        uint64         `json:"period,string"`
	SkippedEpochs uint64         `json:"skipped_epochs,string"`
}

type contractParams struct {
	InflationEnabled      bool                       `json:"inflation_enabled"`
	PolynomialFactors     []sdkmath.LegacyDec        `json:"polynomial_factors"`
	InflationDistribution mint.InflationDistribution `json:"inflation_distribution"`
	EpochsPerPeriod       uint64                     `json:"epochs_per_period,string"`
	PeriodsPerYear        uint64                     `json:"periods_per_year,string"`
	MaxPeriod             uint64                     `json:"max_period,string"`
	HasInflationStarted   bool                       `json:"has_inflation_started"`
}

func ContractSnapshot(state mint.GenesisState) contractState {
	return contractState{contractParams(state.Params), state.Period, state.SkippedEpochs}
}

func (state contractState) genesis() mint.GenesisState {
	return mint.GenesisState{
		Params: mint.Params(state.Params), Period: state.Period, SkippedEpochs: state.SkippedEpochs,
	}
}

// contractStateKey is the x-mint contract's cw-storage-plus Item key.
// Genesis export can run without a block timestamp, so read the snapshot
// directly. The same read avoids a VM call for state-only gRPC responses.
var contractStateKey = []byte("state")

func (k Keeper) ContractState(ctx sdk.Context) (mint.GenesisState, error) {
	addr, active := k.ContractAddr(ctx)
	if !active {
		return mint.GenesisState{}, fmt.Errorf("x/mint contract is not active")
	}
	return k.contractStateAt(ctx, addr)
}

func (k Keeper) contractStateAt(ctx sdk.Context, addr sdk.AccAddress) (mint.GenesisState, error) {
	if *k.wasm == nil {
		return mint.GenesisState{}, fmt.Errorf("x/mint Wasm runtime unavailable")
	}
	data := (*k.wasm).QueryRaw(ctx, addr, contractStateKey)
	var state contractState
	if err := json.Unmarshal(data, &state); err != nil {
		return mint.GenesisState{}, fmt.Errorf("decode x/mint state: %w", err)
	}
	return state.genesis(), nil
}

func (k Keeper) queryContract(ctx sdk.Context, request []byte, response any) error {
	addr, active := k.ContractAddr(ctx)
	if !active || *k.wasm == nil {
		return fmt.Errorf("x/mint Wasm runtime unavailable")
	}
	data, err := (*k.wasm).QuerySmart(ctx, addr, request)
	if err != nil {
		return fmt.Errorf("query x/mint contract: %w", err)
	}
	return json.Unmarshal(data, response)
}

func (k Keeper) queryContractBounded(ctx sdk.Context, addr sdk.AccAddress, request []byte, response any) error {
	if *k.wasm == nil {
		return fmt.Errorf("x/mint Wasm runtime unavailable")
	}
	data, _, err := (*k.wasm).QuerySmartBounded(ctx, addr, request, contractGasLimit)
	if err != nil {
		return fmt.Errorf("query x/mint contract: %w", err)
	}
	return json.Unmarshal(data, response)
}

func (k Keeper) executeContract(ctx sdk.Context, addr sdk.AccAddress, request any) ([]byte, error) {
	if *k.wasm == nil {
		return nil, fmt.Errorf("x/mint Wasm runtime unavailable")
	}
	msg, err := json.Marshal(request)
	if err != nil {
		return nil, err
	}
	// Internal Wasm events have no equivalent in the legacy mint API.
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	data, err := (*k.wasm).Execute(ctx, addr, ContractSender(), msg, nil)
	if err != nil {
		return nil, fmt.Errorf("execute x/mint contract: %w", err)
	}
	return data, nil
}
