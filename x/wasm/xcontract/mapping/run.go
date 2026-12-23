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
	return r, Reconcile(s.Bank, r)
}

// Verify runs every mapper and Reconcile without emitting records. The
// per-module Records functions check one module each and cannot see
// cross-module totals, so an upgrade must call Verify before any Activate.
func Verify(s Stores, blocked []string) (Report, error) {
	discard := func(_, _ []byte) error { return nil }
	return MapAll(s, blocked, func(string) Sink { return discard })
}

// Reconcile checks module totals against the bank store, in every denom: the
// bonded and not-bonded pools hold exactly the staked tokens, the
// distribution account holds the integer part of outstanding rewards plus the
// community pool, and the gov account holds exactly the stored deposits.
func Reconcile(bank storetypes.KVStore, r Report) error {
	bond := r.Staking.BondDenom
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
			return err
		}
		if got.String() != acct.want.String() {
			return fmt.Errorf("reconcile: %s holds %s, expected %s", acct.name, got, acct.want)
		}
	}
	return nil
}
