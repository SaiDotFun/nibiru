package upgrade_test

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestUpgradeSpaceNotice(t *testing.T) {
	s := setupTest(t, 10, nil)
	_, err := s.keeper.GetUpgradeInfoPath() // creates the home data directory
	require.NoError(t, err)
	var buf bytes.Buffer
	ctx := s.ctx.WithLogger(log.NewTMJSONLoggerNoTS(&buf))
	begin := func(height int64) string {
		buf.Reset()
		ctx = ctx.WithBlockHeight(height)
		s.module.BeginBlock(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		return buf.String()
	}
	const notice = "check free disk space before upgrade"
	require.NotContains(t, begin(10), notice)
	plan := types.Plan{Name: "future", Height: 3000}
	require.NoError(t, s.keeper.ScheduleUpgrade(ctx, plan))
	first := begin(11)
	require.Contains(t, first, notice)
	require.Contains(t, first, "available_mib")
	require.NotContains(t, begin(12), notice)
	require.Contains(t, begin(1000), notice)
	s.keeper.ClearUpgradePlan(ctx)
	require.NotContains(t, begin(1001), notice)
	require.NoError(t, s.keeper.ScheduleUpgrade(ctx, plan))
	require.Contains(t, begin(1002), notice)
	s.keeper.SetUpgradeHandler(plan.Name, nil)
	require.Panics(t, func() { begin(2000) })
	require.Contains(t, buf.String(), "BINARY UPDATED BEFORE TRIGGER")
	require.NotContains(t, buf.String(), notice)
	got, found := s.keeper.GetUpgradePlan(ctx)
	require.True(t, found)
	require.Equal(t, plan, got)
}

// TestUpgradeSpaceNoticeDiskError checks that a failed disk query costs one
// error line and never stops the block or changes the plan.
func TestUpgradeSpaceNoticeDiskError(t *testing.T) {
	s := setupTest(t, 10, nil)
	info, err := s.keeper.GetUpgradeInfoPath()
	require.NoError(t, err)
	require.NoError(t, os.RemoveAll(filepath.Dir(info)))
	plan := types.Plan{Name: "future", Height: 3000}
	require.NoError(t, s.keeper.ScheduleUpgrade(s.ctx, plan))
	var buf bytes.Buffer
	ctx := s.ctx.WithLogger(log.NewTMJSONLoggerNoTS(&buf))
	for height := int64(11); height <= 12; height++ {
		ctx = ctx.WithBlockHeight(height)
		require.NotPanics(t, func() {
			s.module.BeginBlock(ctx, sdk.RequestBeginBlock{Header: ctx.BlockHeader()})
		})
	}
	require.Equal(t, 1, strings.Count(buf.String(), "\n"), buf.String())
	require.Contains(t, buf.String(), `"level":"error"`)
	require.Contains(t, buf.String(), "cannot check free disk space before upgrade")
	got, found := s.keeper.GetUpgradePlan(ctx)
	require.True(t, found)
	require.Equal(t, plan, got)
}
