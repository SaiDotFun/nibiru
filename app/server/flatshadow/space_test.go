//go:build pebbledb

package flatshadow

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/upgrade/keeper"
)

// disk reports a chosen amount of free space.
type disk struct {
	vfs.FS
	free  atomic.Uint64
	reads atomic.Int64
}

func (d *disk) GetDiskUsage(string) (vfs.DiskUsage, error) {
	d.reads.Add(1)
	return vfs.DiskUsage{AvailBytes: d.free.Load()}, nil
}

func newDisk(t *testing.T, free uint64) *disk {
	d := &disk{FS: vfs.Default}
	d.free.Store(free)
	vfs.Default = d
	t.Cleanup(func() { vfs.Default = d.FS })
	return d
}

func TestImportFreeSpace(t *testing.T) {
	n := newNode(t)
	defer n.db.Close()
	n.blocks(2)
	source, err := openSource(n.db, log.NewNopLogger())
	require.NoError(t, err)
	s := newChooser(n.dir, log.NewNopLogger())
	require.NoError(t, s.claim())
	d := newDisk(t, importReserve)
	// The reserve alone cannot fit even the first batch.
	require.ErrorIs(t, s.rebuild(t.Context(), n.db, source, true), errLowDisk)
	d.free.Store(512 << 20)
	require.NoError(t, s.rebuild(t.Context(), n.db, source, true))
	require.NoError(t, s.finish(t.Context(), source, n.height+1, true))
}

func TestPlanSpaceNotice(t *testing.T) {
	d := newDisk(t, 4<<30)
	var k keeper.Keeper
	ctx := sdk.Context{}.WithBlockHeight(5).WithLogger(log.NewNopLogger())
	plan := upgradetypes.Plan{Name: "future", Height: 10}
	k.ReportUpgradeSpace(ctx, plan, false)
	require.Zero(t, d.reads.Load())
	k.ReportUpgradeSpace(ctx, plan, true)
	k.ReportUpgradeSpace(ctx.WithBlockHeight(6), plan, true)
	require.EqualValues(t, 1, d.reads.Load())
	k.ReportUpgradeSpace(ctx, plan, false)
	k.ReportUpgradeSpace(ctx, plan, true)
	require.EqualValues(t, 2, d.reads.Load())
}

func TestHistorySpacePause(t *testing.T) {
	d := newDisk(t, historyReserve-1)
	dir := t.TempDir()
	c := cleanup{linked: true, logger: log.NewNopLogger()}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- c.waitForHistorySpace(ctx, dir, time.Millisecond) }()
	require.Eventually(t, func() bool {
		return d.reads.Load() > 1
	}, time.Second, time.Millisecond)
	select {
	case <-done:
		t.Fatal("resumed below reserve")
	default:
	}
	d.free.Store(historyReserve + 1)
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(time.Second):
		t.Fatal("did not resume")
	}
	cancel()
	require.ErrorIs(t, c.waitForHistorySpace(ctx, dir, time.Minute), context.Canceled)
}
