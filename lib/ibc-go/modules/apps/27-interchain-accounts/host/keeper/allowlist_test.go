package keeper_test

import (
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/host/keeper"
)

// TestModuleQuerySafeAllowListUnchanged pins the set of allowed queries to the
// one nibid built with cosmossdk.io/api extension types, so ICA hosts accept
// the same queries after the switch to reading options from the encoded
// descriptors. It sorts both lists: it pins the set, not the order, which the
// host never relies on (it only checks membership).
func TestModuleQuerySafeAllowListUnchanged(t *testing.T) {
	want := []string{
		"/cosmos.auth.v1beta1.Query/Account",
		"/cosmos.auth.v1beta1.Query/AccountAddressByID",
		"/cosmos.auth.v1beta1.Query/AccountInfo",
		"/cosmos.auth.v1beta1.Query/Accounts",
		"/cosmos.auth.v1beta1.Query/ModuleAccountByName",
		"/cosmos.auth.v1beta1.Query/ModuleAccounts",
		"/cosmos.auth.v1beta1.Query/Params",
		"/cosmos.bank.v1beta1.Query/AllBalances",
		"/cosmos.bank.v1beta1.Query/Balance",
		"/cosmos.bank.v1beta1.Query/DenomMetadata",
		"/cosmos.bank.v1beta1.Query/DenomOwners",
		"/cosmos.bank.v1beta1.Query/DenomsMetadata",
		"/cosmos.bank.v1beta1.Query/Params",
		"/cosmos.bank.v1beta1.Query/SendEnabled",
		"/cosmos.bank.v1beta1.Query/SpendableBalanceByDenom",
		"/cosmos.bank.v1beta1.Query/SpendableBalances",
		"/cosmos.bank.v1beta1.Query/SupplyOf",
		"/cosmos.bank.v1beta1.Query/TotalSupply",
		"/cosmos.staking.v1beta1.Query/Delegation",
		"/cosmos.staking.v1beta1.Query/DelegatorDelegations",
		"/cosmos.staking.v1beta1.Query/DelegatorUnbondingDelegations",
		"/cosmos.staking.v1beta1.Query/DelegatorValidator",
		"/cosmos.staking.v1beta1.Query/DelegatorValidators",
		"/cosmos.staking.v1beta1.Query/HistoricalInfo",
		"/cosmos.staking.v1beta1.Query/Params",
		"/cosmos.staking.v1beta1.Query/Pool",
		"/cosmos.staking.v1beta1.Query/Redelegations",
		"/cosmos.staking.v1beta1.Query/UnbondingDelegation",
		"/cosmos.staking.v1beta1.Query/Validator",
		"/cosmos.staking.v1beta1.Query/ValidatorDelegations",
		"/cosmos.staking.v1beta1.Query/ValidatorUnbondingDelegations",
		"/cosmos.staking.v1beta1.Query/Validators",
	}
	got := keeper.NewModuleQuerySafeAllowList()
	sort.Strings(got)
	require.Equal(t, want, got)
}
