package keeper

import (
	"fmt"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/armon/go-metrics"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/telemetry"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
)

// Hooks implements module-specific calls ([epochs.EpochHooks]) that will
// occur at the end of every epoch. Hooks is meant for use with
// `EpochsKeeper.SetHooks`. These functions run outside the normal body of
// transactions.
type Hooks struct {
	K Keeper
}

var _ epochs.EpochHooks = Hooks{}

// Hooks implements module-specific calls that will occur in the ABCI
// BeginBlock logic.
func (k Keeper) Hooks() Hooks {
	return Hooks{k}
}

// BeforeEpochStart is a hook that runs just prior to the start of a new epoch.
func (h Hooks) BeforeEpochStart(ctx sdk.Context, epochIdentifier string, epochNumber uint64) {
	// Perform no operations; we don't need to do anything here
	_, _, _ = ctx, epochIdentifier, epochNumber
}

// AfterEpochEnd is a hook that runs just prior to the first block whose
// timestamp is after the end of an epoch duration.
// AfterEpochEnd mints and allocates coins at the end of each epoch.
// If inflation is disabled as a module parameter, the state for
// "NumSkippedEpochs" increments.
func (h Hooks) AfterEpochEnd(ctx sdk.Context, epochIdentifier string, epochNumber uint64) {
	if epochIdentifier != epochs.DayEpochID {
		return
	}

	if _, active := h.K.ContractAddr(ctx); active {
		if _, err := h.runContractEpoch(ctx, epochIdentifier, epochNumber); err != nil {
			h.K.Logger(ctx).Error("mint epoch failed", "error", err)
		}
		return
	}

	h.legacyEpoch(ctx, epochIdentifier, epochNumber)
}

func recordMintTelemetry(minted, staking, strategic, community sdk.Coin) {
	for _, metric := range []struct {
		name []string
		coin sdk.Coin
	}{
		{[]string{mint.ModuleName, "allocate", "total"}, minted},
		{[]string{mint.ModuleName, "allocate", "staking", "total"}, staking},
		{[]string{mint.ModuleName, "allocate", "strategic", "total"}, strategic},
		{[]string{mint.ModuleName, "allocate", "community_pool", "total"}, community},
	} {
		if !metric.coin.Amount.IsNil() && metric.coin.Amount.IsInt64() {
			telemetry.IncrCounterWithLabels(
				metric.name,
				float32(metric.coin.Amount.Int64()),
				[]metrics.Label{telemetry.NewLabel("denom", minted.Denom)},
			)
		}
	}
}

func emitInflationEvent(ctx sdk.Context, epoch uint64, provision sdkmath.LegacyDec, minted sdk.Coin) {
	ctx.EventManager().EmitEvent(
		sdk.NewEvent(
			mint.EventTypeInflation,
			sdk.NewAttribute(mint.AttributeEpochNumber, fmt.Sprintf("%d", epoch)),
			sdk.NewAttribute(mint.AttributeKeyEpochProvisions, provision.String()),
			sdk.NewAttribute(sdk.AttributeKeyAmount, minted.Amount.String()),
		),
	)
}
