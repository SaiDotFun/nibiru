//go:build pebbledb

package flatshadow

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// node is a full application on Pebble that commits blocks through ABCI.
type node struct {
	t      *testing.T
	dir    string
	db     dbm.DB
	app    *app.NibiruApp
	height int64
	time   time.Time
	parent []byte
}

func newNode(t *testing.T) *node {
	n := &node{t: t, dir: t.TempDir(), time: time.Now().UTC()}
	n.openDB()
	n.app, _ = testapp.NewNibiruTestAppWithDB(n.db, app.GenesisState{})
	return n
}

func (n *node) openDB() {
	db, err := dbm.NewDB("application", dbm.PebbleDBBackend, n.dir)
	require.NoError(n.t, err)
	n.db = db
}

func (n *node) restart() {
	require.NoError(n.t, n.db.Close())
	n.openDB()
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, sims.EmptyAppOptions{})
}

func (n *node) blocks(count int) {
	server := n.app.ABCIServer()
	for range count {
		n.height++
		// Hour-long blocks make the epoch hooks, and so mint, write too.
		n.time = n.time.Add(time.Hour)
		hash := binary.BigEndian.AppendUint64(make([]byte, 24), uint64(n.height))
		_, err := server.FinalizeBlock(n.t.Context(), &abci.RequestFinalizeBlock{
			Height: n.height, Time: n.time, Hash: hash,
			Header: &tmproto.Header{
				Height: n.height, Time: n.time, AppHash: n.app.LastCommitID().Hash,
				LastBlockId: tmproto.BlockID{Hash: n.parent},
			},
		})
		require.NoError(n.t, err)
		_, err = server.Commit(n.t.Context(), &abci.RequestCommit{})
		require.NoError(n.t, err)
		n.parent = hash
	}
}

func (n *node) start() *Shadow {
	s, err := Start(n.app, n.db, n.dir, log.NewNopLogger())
	require.NoError(n.t, err)
	return s
}

// stopCaughtUp waits for the copy to reach the node's height, stops it, and
// compares every record of every store with IAVL.
func (n *node) stopCaughtUp(s *Shadow) {
	n.t.Helper()
	require.Eventually(n.t, func() bool {
		return s.Height() == n.height
	}, time.Minute, 10*time.Millisecond)
	require.NoError(n.t, s.Stop())

	db, raw, err := s.openFlat()
	require.NoError(n.t, err)
	defer db.Close()
	reader, err := history.NewReader(raw, n.height)
	require.NoError(n.t, err)
	defer reader.Close()
	total := 0
	for _, key := range s.keys {
		want := n.app.CommitMultiStore().GetCommitKVStore(key).Iterator(nil, nil)
		got, err := reader.Iterator(key.Name(), nil, nil, false)
		require.NoError(n.t, err)
		for ; want.Valid(); want.Next() {
			require.True(n.t, got.Valid(), key.Name())
			require.Equal(n.t, want.Key(), got.Key(), key.Name())
			require.Equal(n.t, want.Value(), got.Value(), key.Name())
			got.Next()
			total++
		}
		require.False(n.t, got.Valid(), key.Name())
		require.NoError(n.t, got.Error())
		require.NoError(n.t, got.Close())
		require.NoError(n.t, want.Close())
	}
	require.Greater(n.t, total, 100)
	require.NoDirExists(n.t, s.path(checkpointName))
}

func TestShadowFollowsTheApp(t *testing.T) {
	n := newNode(t)
	n.blocks(3)

	s := n.start()
	n.blocks(8)
	n.stopCaughtUp(s)

	// A clean restart continues with the same copy.
	first := n.importHeight(s)
	n.restart()
	s = n.start()
	n.blocks(4)
	n.stopCaughtUp(s)
	require.Equal(t, first, n.importHeight(s))

	// Blocks that ran without the shadow leave a gap, so the copy is rebuilt.
	n.restart()
	n.blocks(2)
	gapEnd := n.height
	s = n.start()
	n.blocks(4)
	n.stopCaughtUp(s)
	require.Greater(t, n.importHeight(s), gapEnd)
}

// importHeight is the height the copy started from.
func (n *node) importHeight(s *Shadow) int64 {
	db, _, err := s.openFlat()
	require.NoError(n.t, err)
	defer db.Close()
	res, err := live.Completed(db)
	require.NoError(n.t, err)
	require.NotNil(n.t, res)
	return res.Height
}

func TestShadowFromGenesis(t *testing.T) {
	n := newNode(t)
	s := n.start()
	n.blocks(5)
	n.stopCaughtUp(s)
}

// A stop at any point of the import must leave files that the next start can
// finish, although the node has moved on and pruned nothing for it.
func TestShadowResumesAnInterruptedImport(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	for _, wait := range []time.Duration{0, time.Millisecond, 5 * time.Millisecond, 20 * time.Millisecond} {
		s := n.start()
		n.blocks(2)
		time.Sleep(wait)
		require.NoError(t, s.Stop())
		n.restart()
	}
	s := n.start()
	n.blocks(2)
	n.stopCaughtUp(s)
}

// A copy that cannot be built must not disturb the node.
func TestShadowFailureLeavesTheNodeRunning(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	// A file where the copy belongs makes the import fail.
	require.NoError(t, os.WriteFile(s.path(checkpointName), []byte("x"), 0o600))
	n.blocks(3)
	<-s.done
	n.blocks(3)
	require.NoError(t, s.Stop())
	require.EqualValues(t, 8, n.app.LastBlockHeight())
}

func TestShadowNeedsPebble(t *testing.T) {
	_, err := Start(&app.NibiruApp{}, dbm.NewMemDB(), t.TempDir(), log.NewNopLogger())
	require.ErrorContains(t, err, "--db-convert")
}

// The copy that followed an IAVL node opens as the application's own store, at
// the same height and with the same state.
func TestOpenTheCopyAsTheMainStore(t *testing.T) {
	_, err := OpenStore(t.TempDir(), false, log.NewNopLogger())
	require.ErrorContains(t, err, "import it first")
	empty, err := OpenStore(t.TempDir(), true, log.NewNopLogger())
	require.NoError(t, err, "a node that joins by state sync starts empty")
	require.NoError(t, empty.Close())

	n := newNode(t)
	n.blocks(3)
	s := n.start()
	n.blocks(3)
	n.stopCaughtUp(s)
	_, err = CloseStore(n.app)
	require.ErrorContains(t, err, "did not select the flat store")

	db, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.NoError(t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(t, err)
	flatApp := app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
	closeStore, err := CloseStore(flatApp)
	require.NoError(t, err)
	require.Equal(t, n.height, flatApp.LastBlockHeight())
	require.NoError(t, closeStore())
	require.NoError(t, db.Close())
}
