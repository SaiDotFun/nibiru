package app_test

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/upgrade"
)

// TestUpgradeSpaceNoticeForTimeTarget uses the real contract, which exposes no
// current plan until block time reaches the target. Operators need the notice
// as soon as the target is stored, not when its height is finally selected.
func TestUpgradeSpaceNoticeForTimeTarget(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	start := time.Unix(1_800_000_000, 0).UTC()
	k := chain.UpgradeKeeper
	_, err := k.GetUpgradeInfoPath() // creates the home data directory
	require.NoError(t, err)
	var buf bytes.Buffer
	ctx = ctx.WithLogger(log.NewTMJSONLoggerNoTS(&buf)).WithBlockHeight(100).WithBlockTime(start)
	begin := func(height int64, blockTime time.Time) string {
		buf.Reset()
		ctx = ctx.WithBlockHeight(height).WithBlockTime(blockTime)
		upgrade.BeginBlocker(k, ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		return buf.String()
	}
	const notice = "check free disk space before upgrade"

	target := start.Add(48*time.Hour + 123*time.Millisecond)
	plan := upgradetypes.Plan{Name: "timed", Time: target}
	require.NoError(t, k.ScheduleUpgrade(ctx, plan))
	first := begin(101, start)
	_, found := k.GetUpgradePlan(ctx)
	require.False(t, found, "a pending time target has no height")
	require.Contains(t, first, notice, "a stored time target must be reported before its height is known")
	require.Contains(t, first, plan.Name)
	require.Contains(t, first, target.Format(time.RFC3339Nano))
	require.Contains(t, first, "available_mib")
	require.NotContains(t, begin(102, start), notice)
	require.Contains(t, begin(1000, start), notice)

	require.NoError(t, k.CancelUpgrade(ctx))
	require.NotContains(t, begin(1001, start), notice)
	require.NoError(t, k.ScheduleUpgrade(ctx, plan))
	require.Contains(t, begin(1002, start), notice)
	target = target.Add(time.Hour)
	plan.Time = target
	require.NoError(t, k.ScheduleUpgrade(ctx, plan))
	require.Contains(t, begin(1003, start), target.Format(time.RFC3339Nano))

	// Reaching the target selects a height, which is news worth one more line.
	selected := begin(1004, target)
	got, found := k.GetUpgradePlan(ctx)
	require.True(t, found)
	require.Greater(t, got.Height, ctx.BlockHeight())
	require.Contains(t, selected, notice)
	require.NotContains(t, begin(1005, target), notice)
}
