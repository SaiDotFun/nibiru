//go:build pebbledb && (nibiru_flat_staged || (nibiru_upgrade_e2e_next && nibiru_flat_upgrade))

package flatshadow

import (
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

// copyBeside runs blocks while a staged copy follows the node.
var copyBeside func(n *node, count int)

func (n *node) restart() {
	require.NoError(n.t, n.db.Close())
	n.openDB()
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.EmptyAppOptions{})
}

func killAt(t *testing.T, dir, step string) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = append(os.Environ(), killDirEnv+"="+dir, killAtEnv+"="+step)
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal(), "%s", out)
}

// state lists every record of every persistent store.
func (n *node) state() []string {
	var out []string
	cms := n.app.CommitMultiStore()
	for _, key := range n.app.GetStoreKeys() {
		if _, ok := key.(*types.KVStoreKey); !ok {
			continue
		}
		it := cms.GetKVStore(key).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out = append(out, fmt.Sprintf("%s/%X=%X", key.Name(), it.Key(), it.Value()))
		}
		require.NoError(n.t, it.Close())
	}
	slices.Sort(out)
	return out
}

// in returns the same node on the files in dir.
func (n *node) in(dir string) *node {
	other := *n
	other.dir = dir
	return &other
}

// importedAt is the height that the copy was imported at.
func (n *node) importedAt() int64 {
	db, err := dbm.NewDB(flatName, dbm.PebbleDBBackend, n.dir)
	require.NoError(n.t, err)
	defer db.Close()
	imported, err := live.Completed(db)
	require.NoError(n.t, err)
	require.NotNil(n.t, imported)
	return imported.Height
}

// runFlat runs one block on the flat store and closes it.
func (n *node) runFlat() []string { return n.runFlatOn("nibiru-localnet-0") }

func (n *node) runFlatOn(chainID string) []string {
	db, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.NoError(n.t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(n.t, err)
	n.app = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.AppOptionsMap{"chain-id": chainID}, option)
	closeStore, err := CloseStore(n.app)
	require.NoError(n.t, err)
	n.blocks(1)
	state := n.state()
	require.NoError(n.t, closeStore())
	require.NoError(n.t, db.Close())
	return state
}

// schedule plans an upgrade in the next block, through the keeper and so in the
// real contract. Call it before the copy starts, which does not see this write.
func (n *node) schedule(plan upgradetypes.Plan) {
	n.t.Helper()
	cache := n.app.CommitMultiStore().CacheMultiStore()
	ctx := sdk.NewContext(cache, tmproto.Header{Height: n.height + 1, Time: n.time}, false, log.NewNopLogger())
	require.True(n.t, n.app.UpgradeKeeper.ContractActive(ctx))
	require.NoError(n.t, n.app.UpgradeKeeper.ScheduleUpgrade(ctx, plan))
	cache.Write()
}
