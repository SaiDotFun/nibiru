package testapp_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	tmdb "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestWriteRetirementBase writes app/testdata/retirement-base.tar.gz. It must
// run on a binary that still mounts the authz, devgas and feeibc stores
// (ud/rome-base, with hashchain.go and hashchain_open.go copied in):
//
//	RETIREMENT_FIXTURE_OUT=DIR go test ./x/nutil/testapp/ -run TestWriteRetirementBase
//	rm -r DIR/data/wasm/cache
//	tar --sort=name --owner=0 --group=0 --mtime=2026-12-23 -C DIR -czf app/testdata/retirement-base.tar.gz .
//
// The chain runs blocks 1-5 with a bank send each, schedules upgrade
// s9-retire at height 6 in block 4, and halts at block 6 as an old node does.
func TestWriteRetirementBase(t *testing.T) {
	out := os.Getenv("RETIREMENT_FIXTURE_OUT")
	if out == "" {
		t.Skip("RETIREMENT_FIXTURE_OUT is not set")
	}
	db, err := tmdb.NewGoLevelDB("application", filepath.Join(out, "data"))
	require.NoError(t, err)
	c, err := testapp.OpenHashChain(db, out, 3)
	require.NoError(t, err)
	send := func() {
		_, err := c.Deliver(1, banktypes.NewMsgSend(c.Addr(1), c.Addr(2),
			sdk.NewCoins(sdk.NewInt64Coin("unibi", 1000))))
		require.NoError(t, err)
	}
	for h := 1; h <= 3; h++ {
		send()
		c.Commit()
	}
	send()
	require.NoError(t, c.App.UpgradeKeeper.ScheduleUpgrade(c.Ctx(),
		upgradetypes.Plan{Name: "s9-retire", Height: 6}))
	c.Commit()
	send()
	require.Panics(t, func() { c.Commit() }, "block 6 must halt for the upgrade")
	bz, err := json.MarshalIndent(c.Hashes, "", "  ")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(out, "hashes.json"), bz, 0o644))
	require.NoError(t, db.Close())
	t.Logf("hashes: %v", c.Hashes)
}
