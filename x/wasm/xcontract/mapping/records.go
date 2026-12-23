package mapping

import (
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// RecordsFunc is the Records field of m2's xcontract.Contract: it streams a
// contract's records from the legacy store, which is still present.
type RecordsFunc = func(ctx sdk.Context, emit func(key, value []byte) error) error

// StakingRecords streams x-staking's records from the x/staking store.
func StakingRecords(key storetypes.StoreKey) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapStaking(ctx.KVStore(key), emit)
		return err
	}
}

// SlashingRecords streams x-slashing's records from the x/slashing store.
func SlashingRecords(key storetypes.StoreKey) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapSlashing(ctx.KVStore(key), emit)
		return err
	}
}

// DistributionRecords streams x-distribution's records; bondDenom is the
// staking bond denom.
func DistributionRecords(key storetypes.StoreKey, bondDenom string) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapDistribution(ctx.KVStore(key), bondDenom, emit)
		return err
	}
}

// GovRecords streams x-gov's records (the raw Go gov store).
func GovRecords(key storetypes.StoreKey) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapGov(ctx.KVStore(key), emit)
		return err
	}
}

// TokenFactoryRecords streams x-tokenfactory's records; it reads bank
// metadata to check each denom.
func TokenFactoryRecords(key, bank storetypes.StoreKey) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapTokenFactory(ctx.KVStore(key), ctx.KVStore(bank), emit)
		return err
	}
}

// BankRecords streams x-bank's records; blocked lists the addresses x-bank
// must refuse to pay.
func BankRecords(key storetypes.StoreKey, blocked []string) RecordsFunc {
	return func(ctx sdk.Context, emit func(key, value []byte) error) error {
		_, err := MapBank(ctx.KVStore(key), blocked, emit)
		return err
	}
}
