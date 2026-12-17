package keeper

import (
	"fmt"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/mint"
)

// MintAndAllocateInflation mints and allocates tokens based on the polynomial
// inflation coefficients and current block height.
//
// Args:
//   - coins: Tokens to be minted.
//   - params:
//
// Returns:
//   - staking: Tokens minted for staking inflation that go to the decentralized
//     validator set and delegators. This is handled by the `auth` module fee
//     collector.
//   - strategic: Tokens minted to the Strategic Reserve, the root account fo the
//     x/sudo module.
//   - community: Tokens minted to the Community Pool, which is managed strictly
//     by on-chain governance.
func (k Keeper) MintAndAllocateInflation(
	ctx sdk.Context,
	coins sdk.Coin,
	params mint.Params,
) (
	staking, strategic, community sdk.Coin,
	err error,
) {
	// skip as no coins need to be minted
	if coins.Amount.IsNil() || !coins.Amount.IsPositive() {
		return sdk.Coin{}, sdk.Coin{}, sdk.Coin{}, nil
	}

	// Mint coins for distribution
	if err := k.MintCoins(ctx, coins); err != nil {
		return sdk.Coin{}, sdk.Coin{}, sdk.Coin{}, err
	}

	// Allocate minted coins according to allocation proportions (staking, strategic, community pool)
	return k.AllocatePolynomialInflation(ctx, coins, params)
}

// MintCoins calls the underlying [BankKeeper] mints tokens "coin".
func (k Keeper) MintCoins(ctx sdk.Context, coin sdk.Coin) error {
	coins := sdk.Coins{coin}
	return k.bankKeeper.MintCoins(ctx, mint.ModuleName, coins)
}

// AllocatePolynomialInflation allocates coins from the inflation to external
// modules according to proportions:
//
// Returns:
//   - staking: Tokens minted for staking inflation that go to the decentralized
//     validator set and delegators. This is handled by the `auth` module fee
//     collector.
//   - strategic: Tokens minted to the Strategic Reserve, the root account fo the
//     x/sudo module.
//   - community: Tokens minted to the Community Pool, which is managed strictly
//     by on-chain governance.
func (k Keeper) AllocatePolynomialInflation(
	ctx sdk.Context,
	mintedCoin sdk.Coin,
	params mint.Params,
) (
	staking, strategic, community sdk.Coin,
	err error,
) {
	distribution := params.InflationDistribution
	staking = k.GetProportions(ctx, mintedCoin, distribution.StakingRewards)
	community = k.GetProportions(ctx, mintedCoin, distribution.CommunityPool)
	return k.allocateMintedCoins(ctx, staking, community)
}

func (k Keeper) allocateMintedCoins(ctx sdk.Context, staking, community sdk.Coin) (
	stakingReward, strategic, communityReward sdk.Coin,
	err error,
) {
	inflationModuleAddr := k.accountKeeper.GetModuleAddress(mint.ModuleName)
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

// GetProportions calculates the proportion of coins that is to be
// allocated during inflation for a given distribution.
func (k Keeper) GetProportions(
	_ sdk.Context,
	coin sdk.Coin,
	proportion sdkmath.LegacyDec,
) sdk.Coin {
	return sdk.Coin{
		Denom:  coin.Denom,
		Amount: sdkmath.LegacyNewDecFromInt(coin.Amount).Mul(proportion).TruncateInt(),
	}
}

// GetCirculatingSupply returns the bank supply of the mintDenom excluding the
// team allocation in the first year
func (k Keeper) GetCirculatingSupply(ctx sdk.Context, mintDenom string) sdkmath.Int {
	return k.bankKeeper.GetSupply(ctx, mintDenom).Amount
}

// GetInflationRate returns the inflation rate for the current period.
func (k Keeper) GetInflationRate(ctx sdk.Context, mintDenom string) sdkmath.LegacyDec {
	rate, err := k.readInflationRate(ctx, mintDenom)
	if err != nil {
		panic(err)
	}
	return rate
}

func (k Keeper) readInflationRate(ctx sdk.Context, mintDenom string) (sdkmath.LegacyDec, error) {
	provision, err := k.readEpochMintProvision(ctx)
	if err != nil {
		return sdkmath.LegacyDec{}, err
	}
	if provision.IsZero() {
		return sdkmath.LegacyZeroDec(), nil
	}

	supply := k.GetCirculatingSupply(ctx, mintDenom)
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

func (k Keeper) GetEpochMintProvision(ctx sdk.Context) sdkmath.LegacyDec {
	provision, err := k.readEpochMintProvision(ctx)
	if err != nil {
		panic(err)
	}
	return provision
}

func (k Keeper) readEpochMintProvision(ctx sdk.Context) (sdkmath.LegacyDec, error) {
	if _, active := k.ContractAddr(ctx); active {
		var provision sdkmath.LegacyDec
		err := k.queryContract(ctx, []byte(`{"epoch_mint_provision":{}}`), &provision)
		return provision, err
	}
	return mint.CalculateEpochMintProvision(k.GetParams(ctx), k.CurrentPeriod.Peek(ctx)), nil
}
