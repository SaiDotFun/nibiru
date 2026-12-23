package app_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// laneRulesUpgradeName is the software upgrade that activates lane rules.
const laneRulesUpgradeName = "v2.26.0"

// activateLaneRules applies the activating upgrade through the real upgrade
// keeper and commits it, so the next proposal height enforces lane rules.
func (f *laneE2EFixture) activateLaneRules(t testing.TB) {
	t.Helper()
	keeper := f.deps.App.UpgradeKeeper
	ctx := f.deps.Ctx().WithBlockHeight(f.deps.App.LastBlockHeight())
	if !keeper.HasHandler(laneRulesUpgradeName) {
		keeper.SetUpgradeHandler(laneRulesUpgradeName, func(
			_ sdk.Context, _ upgradetypes.Plan, versions module.VersionMap,
		) (module.VersionMap, error) {
			return versions, nil
		})
	}
	keeper.ApplyUpgrade(ctx, upgradetypes.Plan{
		Name: laneRulesUpgradeName, Height: ctx.BlockHeight(),
	})
	f.deps.App.Commit()
}

// TestProcessProposalEnforcesOracleFirst proves a block that runs an unrelated
// tx before an oracle call is accepted before the upgrade and rejected after
// it, while an earlier tx of the oracle caller may still precede its call.
func TestProcessProposalEnforcesOracleFirst(t *testing.T) {
	for _, resolved := range []bool{true, false} {
		t.Run(fmt.Sprintf("resolved=%t", resolved), func(t *testing.T) {
			f := newLaneE2EFixture(t, resolved)
			trade := f.tx(t, f.traders[0], 0, 1_000, false, f.other, `{"claim":{}}`)
			x := f.tx(t, f.feederA, 0, 1_000, false, f.other, `{"claim":{}}`)
			pa := f.tx(t, f.feederA, 1, 0, false, f.oracle, setPricesMsg)
			pb := f.tx(t, f.feederB, 0, 0, false, f.oracle, setPriceMsg)

			require.True(t, f.process(trade, pb), "stock behavior before the upgrade")

			f.activateLaneRules(t)
			require.False(t, f.process(trade, pb), "unrelated tx before an oracle call")
			require.False(t, f.process(pb, trade, x, pa), "unrelated tx between oracle calls")
			require.True(t, f.process(pb, trade), "oracle first")
			require.True(t, f.process(x, pa, pb, trade), "caller's earlier tx")
			require.True(t, f.process(trade), "no oracle call")
		})
	}
}
