package keeper

import (
	"encoding/json"
	"fmt"
	"time"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

const contractGasLimit uint64 = 3_000_000

func ContractSender() sdk.AccAddress { return authtypes.NewModuleAddress("x-mint-adapter") }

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

// Marshal returns the protobuf encoding that activation compares between the
// legacy store and the contract.
func (state contractState) Marshal() ([]byte, error) {
	genesis := state.genesis()
	return genesis.Marshal()
}

func (state contractState) genesis() mint.GenesisState {
	return mint.GenesisState{
		Params: mint.Params(state.Params), Period: state.Period, SkippedEpochs: state.SkippedEpochs,
	}
}

// Genesis export can run without a block timestamp, so ContractState reads
// the snapshot directly. The same read avoids a VM call for state-only gRPC
// responses.
func (k Keeper) ContractState(ctx sdk.Context) (mint.GenesisState, error) {
	addr, active := k.ContractAddr(ctx)
	if !active {
		return mint.GenesisState{}, fmt.Errorf("x/mint contract is not active")
	}
	return k.contractStateAt(ctx, addr)
}

func (k Keeper) contractStateAt(ctx sdk.Context, addr sdk.AccAddress) (mint.GenesisState, error) {
	state, err := xcontract.StateAt[contractState](ctx, k.wasm, contractRole, addr)
	return state.genesis(), err
}

func (k Keeper) queryContract(ctx sdk.Context, request []byte, response any) error {
	addr, active := k.ContractAddr(ctx)
	if !active {
		return fmt.Errorf("x/mint Wasm runtime unavailable")
	}
	// Before the first block after restart, the latest query header has no time.
	// Mint calculations ignore time, but Wasm requires a positive timestamp.
	if ctx.BlockTime().IsZero() {
		ctx = ctx.WithBlockTime(time.Unix(0, 1).UTC())
	}
	data, err := k.wasm.QueryFixedContract(ctx, addr, request)
	if err != nil {
		return fmt.Errorf("query x/mint contract: %w", err)
	}
	return json.Unmarshal(data, response)
}

const contractRole = "x/mint"

func (k Keeper) ContractAddr(ctx sdk.Context) (sdk.AccAddress, bool) {
	return k.wasm.XContract(ctx, contractRole)
}

func (k Keeper) executeContract(ctx sdk.Context, addr, sender sdk.AccAddress, request any) error {
	msg, err := json.Marshal(request)
	if err != nil {
		return err
	}
	_, err = wasmkeeper.NewDefaultPermissionKeeper(k.wasm).Execute(ctx.WithEventManager(sdk.NewEventManager()), addr, sender, msg, nil)
	return err
}

func (k Keeper) supplyQuery(ctx sdk.Context, name string) (sdkmath.LegacyDec, error) {
	supply := k.bankKeeper.GetSupply(ctx, appconst.DENOM_UNIBI).Amount
	request, err := json.Marshal(map[string]map[string]string{name: {"supply": supply.String()}})
	if err != nil {
		return sdkmath.LegacyDec{}, err
	}
	var value sdkmath.LegacyDec
	err = k.queryContract(ctx, request, &value)
	return value, err
}
