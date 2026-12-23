package app_test

import (
	"fmt"
	"math/rand/v2"
	"testing"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// laneRulesUpgradeName is the software upgrade that activates lane rules.
const laneRulesUpgradeName = "v2.27.0"

// commitBlock runs write on the state of the next height and commits it.
func (f *laneE2EFixture) commitBlock(write func(ctx sdk.Context)) {
	store := f.deps.App.CommitMultiStore()
	header := f.deps.Ctx().BlockHeader()
	header.Height = f.height()
	header.Time = laneE2EBlockTime
	write(sdk.NewContext(store, header, false, f.deps.App.Logger()))
	store.Commit()
}

// activateLaneRules applies the activating upgrade through the real upgrade
// keeper and commits it, so the next proposal height enforces lane rules.
func (f *laneE2EFixture) activateLaneRules() {
	keeper := f.deps.App.UpgradeKeeper
	if !keeper.HasHandler(laneRulesUpgradeName) {
		keeper.SetUpgradeHandler(laneRulesUpgradeName, func(
			_ sdk.Context, _ upgradetypes.Plan, versions module.VersionMap,
		) (module.VersionMap, error) {
			return versions, nil
		})
	}
	f.commitBlock(func(ctx sdk.Context) {
		keeper.ApplyUpgrade(ctx, upgradetypes.Plan{
			Name: laneRulesUpgradeName, Height: ctx.BlockHeight(),
		})
	})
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

			f.activateLaneRules()
			require.False(t, f.process(trade, pb), "unrelated tx before an oracle call")
			require.False(t, f.process(pb, trade, x, pa), "unrelated tx between oracle calls")
			require.True(t, f.process(pb, trade), "oracle first")
			require.True(t, f.process(x, pa, pb, trade), "caller's earlier tx")
			require.True(t, f.process(trade), "no oracle call")
		})
	}
}

// TestLaneRulesPrepareProposal proves what PrepareProposal does with lane
// rules active when an oracle call is skipped after its caller's earlier tx X
// was promoted. Other feeders' calls lead the block, so they are unaffected.
func TestLaneRulesPrepareProposal(t *testing.T) {
	f := newLaneE2EFixture(t, true)
	f.activateLaneRules()
	x := f.tx(t, f.feederA, 0, 1_000, false, f.other, `{"claim":{}}`)
	pa := f.tx(t, f.feederA, 1, 0, false, f.oracle, setPricesMsg)
	paBadSig := f.tx(t, f.feederA, 1, 0, true, f.oracle, setPricesMsg)
	y := f.tx(t, f.feederB, 0, 1_000, false, f.other, `{"claim":{}}`)
	pb := f.tx(t, f.feederB, 0, 0, false, f.oracle, setPriceMsg)
	pbAfterY := f.tx(t, f.feederB, 1, 0, false, f.oracle, setPriceMsg)
	fill := f.tx(t, f.keep, 0, 0, false, f.perp, triggerFillMsg)

	for _, tc := range []struct {
		name      string
		txs, want [][]byte
	}{
		{"all valid", [][]byte{fill, x, pa, pb}, [][]byte{pb, x, pa, fill}},
		{"rejected call", [][]byte{fill, x, paBadSig, pb}, [][]byte{pb, x, fill}},
		{"interleaved callers", [][]byte{x, y, pa, pbAfterY}, [][]byte{x, pa, y, pbAfterY}},
		// PB would follow X without justifying it, so it waits a block.
		{"rejected call before a mixed group",
			[][]byte{x, y, paBadSig, pbAfterY}, [][]byte{x, y}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			txs, accepted := f.prepareAndProcess(1_000_000, tc.txs...)
			require.Equal(t, tc.want, txs)
			require.True(t, accepted)
		})
	}
}

// TestProcessProposalEnforcesPriorityLaneBytes proves the oracle and zero-gas
// lanes may fill exactly their share of Block.MaxBytes and no more.
func TestProcessProposalEnforcesPriorityLaneBytes(t *testing.T) {
	f := newLaneE2EFixture(t, true)
	pb := f.tx(t, f.feederB, 0, 0, false, f.oracle, setPriceMsg)
	fill := f.tx(t, f.keep, 0, 0, false, f.perp, triggerFillMsg)
	trade := f.tx(t, f.traders[0], 0, 1_000, false, f.other, `{"claim":{}}`)

	setMaxBytes := func(maxBytes int64) {
		f.commitBlock(func(ctx sdk.Context) {
			params := f.deps.App.GetConsensusParams(ctx)
			params.Block.MaxBytes = maxBytes
			f.deps.App.StoreConsensusParams(ctx, params)
		})
	}
	setMaxBytes(4 * proposalTxsSize(pb, fill))
	f.activateLaneRules()
	require.True(t, f.process(pb, fill, trade), "at the cap")

	setMaxBytes(4*proposalTxsSize(pb, fill) - 1)
	require.False(t, f.process(pb, fill, trade), "over the cap")
	txs, accepted := f.prepareAndProcess(1_000_000, pb, fill, trade)
	require.Equal(t, [][]byte{pb, trade}, txs)
	require.True(t, accepted)
}

// TestLaneRulesRealPropertyPassesProcess is the liveness property of the lane
// rules: ProcessProposal accepts every block PrepareProposal builds while the
// rules are active, for random really signed candidates and budgets. When all
// candidates fit and are valid, none is left out. It takes the environment
// variables of [TestPrepareProposalLanesRealPropertyPassesProcess].
func TestLaneRulesRealPropertyPassesProcess(t *testing.T) {
	iterations := lanePropertyEnvInt(t, "NIBIRU_LANE_REAL_PROPERTY_ITERS", 150)
	if testing.Short() {
		iterations = min(iterations, 20)
	}
	seed := lanePropertySeed(t)
	for _, resolved := range []bool{true, false} {
		t.Run(fmt.Sprintf("resolved=%t", resolved), func(t *testing.T) {
			f := newLaneE2EFixture(t, resolved)
			f.activateLaneRules()
			rng := rand.New(rand.NewPCG(seed, seed^0x5851f42d4c957f2d))
			reordered, complete := 0, 0
			for iteration := range iterations {
				candidates := &laneRealCandidates{
					t: t, f: f, rng: rng, nextSeq: map[string]uint64{},
				}
				candidates.generate(4 + rng.IntN(25))
				maxTxBytes := max(1,
					proposalTxsSize(candidates.txs...)*int64(10+rng.IntN(500))/100)
				allValid := f.process(candidates.txs...)
				if allValid || rng.IntN(15) == 0 {
					maxTxBytes = -1
				}
				txs, accepted := f.prepareAndProcess(maxTxBytes, candidates.txs...)
				require.Truef(t, accepted, "seed %d iteration %d", seed, iteration)
				if allValid {
					complete++
					require.ElementsMatch(t, candidates.txs, txs)
				}
				if len(txs) > 0 && !f.process(candidates.txs...) {
					reordered++
				}
			}
			t.Logf("seed %d: %d iterations, %d already valid in arrival order, "+
				"%d not", seed, iterations, complete, reordered)
			require.Positive(t, reordered)
		})
	}
}
