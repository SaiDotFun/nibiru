package app_test

import (
	"archive/tar"
	"compress/gzip"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	tmdb "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// TestInertStoreRetirementOnBaseChain continues a chain that a binary with
// the authz, devgas and feeibc stores wrote (testdata/retirement-base.tar.gz,
// see TestWriteRetirementBase). That chain halted at height 6 for upgrade
// s9-retire. This binary cannot run the earlier blocks: it refuses to start
// on them unless the retirement is next. So it shows that the old chain's
// last commit loads unchanged, that block 6 drops the three stores and keeps
// every other one, and that the chain then keeps producing blocks and
// restarts on the same hash.
func TestInertStoreRetirementOnBaseChain(t *testing.T) {
	home := t.TempDir()
	untarGz(t, "testdata/retirement-base.tar.gz", home)
	var baseHashes []string
	bz, err := os.ReadFile(filepath.Join(home, "hashes.json"))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(bz, &baseHashes))
	require.Len(t, baseHashes, 5)

	// Without the retirement upgrade this binary refuses the old chain.
	refused, err := tmdb.NewGoLevelDB("application", filepath.Join(home, "data"))
	require.NoError(t, err)
	require.PanicsWithValue(t, "cannot drop authz without a scheduled store deletion at height 6",
		func() { _, _ = testapp.OpenHashChain(refused, home, 3) })
	require.NoError(t, refused.Close())

	retire := upgrades.InertStoreRetirement{}.Upgrade("s9-retire")
	previous := app.Upgrades
	defer func() { app.Upgrades = previous }()
	app.Upgrades = append(append([]upgrades.Upgrade{}, previous...), retire)

	open := func() (*testapp.HashChain, tmdb.DB) {
		db, err := tmdb.NewGoLevelDB("application", filepath.Join(home, "data"))
		require.NoError(t, err)
		c, err := testapp.OpenHashChain(db, home, 3)
		require.NoError(t, err)
		return c, db
	}
	send := func(c *testapp.HashChain) {
		_, err := c.Deliver(1, banktypes.NewMsgSend(c.Addr(1), c.Addr(2),
			sdk.NewCoins(sdk.NewInt64Coin("unibi", 1000))))
		require.NoError(t, err)
	}
	storeNames := func(ms *rootmulti.Store, height int64) map[string]bool {
		info, err := ms.GetCommitInfo(height)
		require.NoError(t, err)
		names := map[string]bool{}
		for _, s := range info.StoreInfos {
			names[s.Name] = true
		}
		return names
	}

	// Opening begins block 6, whose BeginBlock applies the retirement.
	c, db := open()
	ms := c.App.CommitMultiStore().(*rootmulti.Store)
	last := ms.LastCommitID()
	require.Equal(t, int64(5), last.Version)
	require.Equal(t, baseHashes[4], hex.EncodeToString(last.Hash),
		"the old chain's last commit must load unchanged")
	before := storeNames(ms, 5)

	for h := 6; h <= 8; h++ {
		send(c)
		c.Commit()
	}
	require.Equal(t, int64(6), c.App.UpgradeKeeper.GetDoneHeight(c.Ctx(), retire.UpgradeName))
	after := storeNames(ms, 6)
	for _, name := range retire.StoreUpgrades.Deleted {
		require.True(t, before[name], "%s must exist before the retirement", name)
		require.False(t, after[name], "%s must be gone after the retirement", name)
		delete(before, name)
	}
	require.Equal(t, before, after, "every other store must survive")
	require.Equal(t, after, storeNames(ms, 8))

	// A restart lands on the same commit and keeps going.
	head := ms.LastCommitID()
	require.Equal(t, c.Hashes[len(c.Hashes)-1], hex.EncodeToString(head.Hash))
	require.NoError(t, db.Close())
	c, db = open()
	defer db.Close()
	require.Equal(t, head, c.App.CommitMultiStore().LastCommitID())
	send(c)
	c.Commit()
	require.Equal(t, int64(9), c.App.LastBlockHeight())
}

func untarGz(t *testing.T, path, dir string) {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	gz, err := gzip.NewReader(f)
	require.NoError(t, err)
	tr := tar.NewReader(gz)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return
		}
		require.NoError(t, err)
		target := filepath.Join(dir, filepath.Clean(hdr.Name))
		switch hdr.Typeflag {
		case tar.TypeDir:
			require.NoError(t, os.MkdirAll(target, 0o755))
		case tar.TypeReg:
			require.NoError(t, os.MkdirAll(filepath.Dir(target), 0o755))
			out, err := os.Create(target)
			require.NoError(t, err)
			_, err = io.Copy(out, tr)
			require.NoError(t, err)
			require.NoError(t, out.Close())
		}
	}
}
