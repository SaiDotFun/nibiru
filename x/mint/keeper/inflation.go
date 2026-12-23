package keeper

import (
	"fmt"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/mint"
)

// Legacy execution preserves partial writes when replaying pre-upgrade blocks.
func (k Keeper) MintAndAllocateInflation(ctx sdk.Context, coins sdk.Coin, params mint.Params) (staking, strategic, community sdk.Coin, err error) {
	if coins.Amount.IsNil() || !coins.Amount.IsPositive() {
		return
	}
	if err = k.bankKeeper.MintCoins(ctx, mint.ModuleName, sdk.Coins{coins}); err != nil {
		return
	}
	share := func(ratio sdkmath.LegacyDec) sdk.Coin {
		return sdk.NewCoin(coins.Denom, sdkmath.LegacyNewDecFromInt(coins.Amount).Mul(ratio).TruncateInt())
	}
	staking = share(params.InflationDistribution.StakingRewards)
	community = share(params.InflationDistribution.CommunityPool)
	inflationModuleAddr := k.moduleAddr
	// Allocate staking rewards into fee collector account.
	if err := k.bankKeeper.SendCoinsFromModuleToModule(
		ctx,
		mint.ModuleName,
		k.feeCollectorName,
		sdk.NewCoins(staking),
	); err != nil {
		return staking, strategic, sdk.Coin{}, err
	}

	// Allocate community pool rewards into community pool.
	if err = k.distrKeeper.FundCommunityPool(
		ctx,
		sdk.NewCoins(community),
		inflationModuleAddr,
	); err != nil {
		return staking, strategic, community, err
	}

	// Remaining balance is strategic reserve allocation to the root account
	// of the x/sudo module
	strategic = k.bankKeeper.GetBalance(ctx, inflationModuleAddr, appconst.DENOM_UNIBI)
	strategicAccountAddr, err := k.sudoKeeper.GetRootAddr(ctx)
	if err != nil {
		err := fmt.Errorf("inflation error: failed to get sudo root account: %w", err)
		k.Logger(ctx).Error(err.Error())
		return staking, strategic, community, err
	}

	if err = k.bankKeeper.SendCoinsFromModuleToAccount(
		ctx, mint.ModuleName, strategicAccountAddr, sdk.NewCoins(strategic),
	); err != nil {
		err := fmt.Errorf("inflation error: failed to send coins to sudo root account: %w", err)
		k.Logger(ctx).Error(err.Error())
		return staking, strategic, community, err
	}

	return staking, strategic, community, ctx.EventManager().EmitTypedEvents(
		&mint.EventInflationDistribution{
			StakingRewards:   staking,
			StrategicReserve: strategic,
			CommunityPool:    community,
		})
}

func (k Keeper) readInflationRate(ctx sdk.Context, mintDenom string) (sdkmath.LegacyDec, error) {
	if _, active := k.ContractAddr(ctx); active {
		return k.supplyQuery(ctx, "inflation_rate")
	}
	provision, err := k.readEpochMintProvision(ctx)
	if err != nil {
		return sdkmath.LegacyDec{}, err
	}
	if provision.IsZero() {
		return sdkmath.LegacyZeroDec(), nil
	}

	supply := k.bankKeeper.GetSupply(ctx, mintDenom).Amount
	if supply.IsZero() {
		return sdkmath.LegacyZeroDec(), nil
	}

	params, err := k.readParams(ctx)
	if err != nil {
		return sdkmath.LegacyDec{}, err
	}
	return provision.
		MulInt64(int64(params.EpochsPerPeriod)).
		MulInt64(int64(params.PeriodsPerYear)).
		Quo(sdkmath.LegacyNewDecFromInt(supply)).
		Mul(sdkmath.LegacyNewDec(100)), nil
}

func (k Keeper) readEpochMintProvision(ctx sdk.Context) (sdkmath.LegacyDec, error) {
	if _, active := k.ContractAddr(ctx); active {
		var provision sdkmath.LegacyDec
		err := k.queryContract(ctx, []byte(`{"epoch_mint_provision":{}}`), &provision)
		return provision, err
	}
	return mint.CalculateEpochMintProvision(k.GetParams(ctx), k.CurrentPeriod.Peek(ctx)), nil
}

// legacyEpoch replays blocks before registration.
func (h Hooks) legacyEpoch(ctx sdk.Context, epochIdentifier string, epochNumber uint64) {
	params := h.K.GetParams(ctx)

	// Skip inflation if it is disabled and increment number of skipped epochs
	if !params.InflationEnabled {
		var prevSkippedEpochs uint64
		if !params.HasInflationStarted {
			// If the inflation never started, we use epochNumber as the number of skipped epochs
			// to avoid missing periods when we upgrade a chain.
			h.K.NumSkippedEpochs.Set(ctx, epochNumber)
			prevSkippedEpochs = epochNumber
		} else {
			prevSkippedEpochs = h.K.NumSkippedEpochs.Next(ctx)
		}

		h.K.Logger(ctx).Debug(
			"skipping inflation mint and allocation",
			"height", ctx.BlockHeight(),
			"epoch-id", epochIdentifier,
			"epoch-number", epochNumber,
			"skipped-epochs", prevSkippedEpochs,
		)
		return
	}

	// mint coins, update supply
	period := h.K.CurrentPeriod.Peek(ctx)
	epochsPerPeriod := params.EpochsPerPeriod

	epochMintProvision := mint.CalculateEpochMintProvision(
		params,
		period,
	)

	if !epochMintProvision.IsPositive() {
		h.K.Logger(ctx).Error(
			"SKIPPING INFLATION: negative epoch mint provision",
			"value", epochMintProvision.String(),
		)
		return
	}

	mintedCoin := sdk.Coin{
		Denom:  appconst.DENOM_UNIBI,
		Amount: epochMintProvision.TruncateInt(),
	}

	staking, strategic, communityPool, err := h.K.MintAndAllocateInflation(ctx, mintedCoin, params)
	if err != nil {
		h.K.Logger(ctx).Error(
			"SKIPPING INFLATION: failed to mint and allocate inflation",
			"error", err,
		)
		return
	}

	// If period is passed, update the period. A period is
	// passed if the current epoch number surpasses the epochsPerPeriod for the
	// current period. Skipped epochs are subtracted to only account for epochs
	// where inflation minted tokens.
	//
	// Examples:
	//  Given, epochNumber = 1, period = 0, epochPerPeriod = 30, skippedEpochs = 0
	//    => 1 - 30 * 0 - 0 < 30
	//    => nothing to do here
	//  Given, epochNumber = 70, period = 1, epochPerPeriod = 30, skippedEpochs = 10
	//    => 70 - 1 * 30 - 10 >= 30
	//    => a period has ended! we set a new period
	//  Given, epochNumber = 42099, period = 0, epochPerPeriod = 30, skippedEpochs = 42069
	//    => 42099 - 0 * 30 - 42069 >= 30
	//    => a period has ended! we set a new period
	numSkippedEpochs := h.K.NumSkippedEpochs.Peek(ctx)
	if int64(epochNumber)-
		int64(epochsPerPeriod*period)-
		int64(numSkippedEpochs) >= int64(epochsPerPeriod) {
		periodBeforeIncrement := h.K.CurrentPeriod.Next(ctx)

		h.K.Logger(ctx).Info(fmt.Sprintf("setting new period: %d", periodBeforeIncrement+1))
	}

	recordMintTelemetry(mintedCoin, staking, strategic, communityPool)
	emitInflationEvent(ctx, epochNumber-numSkippedEpochs, epochMintProvision, mintedCoin)
}
