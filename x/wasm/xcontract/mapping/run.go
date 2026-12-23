package mapping

import (
	"fmt"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Stores are the Go module stores read at one height.
type Stores struct {
	Bank, Staking, Slashing, Distribution, Gov, TokenFactory storetypes.KVStore
}

// Report is what one full mapping proves.
type Report struct {
	Bank         BankTotals
	Staking      StakingTotals
	Slashing     SlashingTotals
	Distribution DistrTotals
	Gov          GovTotals
	TokenFactory TFTotals
	// Surplus is what a module account holds beyond its module's records,
	// by account name. Gov accepts bank sends and EVM transfers skip the
	// blocked list, so anyone can add a surplus; it is reported, not fatal.
	Surplus map[string]sdk.Coins
}

// MapAll maps every module in turn, sending each module's records to
// sink(module). blocked lists the addresses x-bank must refuse to pay. Then it
// reconciles the module totals against bank balances:
// staking pools, the distribution account and the gov deposit account.
func MapAll(s Stores, blocked []string, sink func(module string) Sink) (Report, error) {
	var r Report
	var err error
	if r.Bank, err = MapBank(s.Bank, blocked, sink("bank")); err != nil {
		return r, err
	}
	if r.Staking, err = MapStaking(s.Staking, sink("staking")); err != nil {
		return r, err
	}
	if r.Slashing, err = MapSlashing(s.Slashing, sink("slashing")); err != nil {
		return r, err
	}
	if r.Distribution, err = MapDistribution(s.Distribution, r.Staking.BondDenom, sink("distribution")); err != nil {
		return r, err
	}
	if r.Gov, err = MapGov(s.Gov, sink("gov")); err != nil {
		return r, err
	}
	if r.TokenFactory, err = MapTokenFactory(s.TokenFactory, s.Bank, sink("tokenfactory")); err != nil {
		return r, err
	}
	r.Surplus, err = Reconcile(s.Bank, r)
	return r, err
}

// Verify runs every mapper and Reconcile without emitting records. The
// per-module Records functions check one module each and cannot see
// cross-module totals, so an upgrade must call Verify before any Activate.
func Verify(s Stores, blocked []string) (Report, error) {
	discard := func(_, _ []byte) error { return nil }
	return MapAll(s, blocked, func(string) Sink { return discard })
}

// Reconcile checks module totals against the bank store, in every denom: the
// bonded and not-bonded pools hold at least the staked tokens, the
// distribution account at least the integer part of outstanding rewards plus
// the community pool, and the gov account at least the stored deposits. A
// shortfall is an error; it returns any surplus by account name.
func Reconcile(bank storetypes.KVStore, r Report) (map[string]sdk.Coins, error) {
	bond := r.Staking.BondDenom
	surplus := map[string]sdk.Coins{}
	for _, acct := range []struct {
		name string
		addr sdk.AccAddress
		want sdk.Coins
	}{
		{"bonded pool", BondedPoolAddr, sdk.NewCoins(sdk.NewCoin(bond, r.Staking.Bonded))},
		{"not-bonded pool", NotBondedPoolAddr, sdk.NewCoins(sdk.NewCoin(bond, r.Staking.NotBonded))},
		{"distribution account", DistributionModuleAddr, r.Distribution.Expected},
		{"gov account", GovModuleAddr, r.Gov.Deposits},
	} {
		got, err := bankCoins(bank, acct.addr)
		if err != nil {
			return nil, err
		}
		extra, short := got.SafeSub(acct.want...)
		if short {
			return nil, fmt.Errorf("reconcile: %s holds %s, expected at least %s", acct.name, got, acct.want)
		}
		if !extra.IsZero() {
			surplus[acct.name] = extra
		}
	}
	return surplus, nil
}
