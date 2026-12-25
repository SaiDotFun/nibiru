//go:build pebbledb

package flatshadow

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"syscall"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/flatswitch"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

const (
	switchAt    = 8
	killDirEnv  = "FLATSWITCH_TEST_DIR"
	killAtEnv   = "FLATSWITCH_TEST_KILL_AT"
	scheduleEnv = "FLATSWITCH_TEST_SCHEDULED"
	joinChild   = "join" // value of scheduleEnv for a new node with state sync
)

// Set only in a staged build. childChoose switches at a height that a flag
// gives. copyBeside runs count blocks while a copy follows the node.
var (
	childChoose func(dir string) (bool, error)
	copyBeside  func(n *node, count int)
)

// switchDirect moves a stopped node to the flat store at its next height with
// the import and checks of a scheduled upgrade, without needing a plan.
func (n *node) switchDirect() {
	n.t.Helper()
	db, err := dbm.NewDB("application", engine, n.dir)
	require.NoError(n.t, err)
	defer func() { require.NoError(n.t, db.Close()) }()
	source, err := openSource(db, log.NewNopLogger())
	require.NoError(n.t, err)
	s := newChooser(n.dir, log.NewNopLogger())
	height := source.last.Version + 1
	require.ErrorIs(n.t, s.finish(n.t.Context(), source, height, false), flatswitch.ErrNotReady)
	require.NoError(n.t, s.rebuild(n.t.Context(), db, source, false))
	require.NoError(n.t, s.finish(n.t.Context(), source, height, false))
}

// engine holds application.db in all tests that do not run in a child process.
var engine = dbm.PebbleDBBackend

// node is a full application that commits blocks through ABCI.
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
	db, err := dbm.NewDB("application", engine, n.dir)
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

// TestMain also serves as the child process that killAt kills.
func TestMain(m *testing.M) {
	dir := os.Getenv(killDirEnv)
	if dir == "" {
		// EmptyAppOptions puts mapped Wasm modules under the working directory.
		// Give each test process its own cache, including during parallel CI runs.
		work, err := os.MkdirTemp("", "flatshadow-*")
		if err != nil {
			panic(err)
		}
		if err := os.Chdir(work); err != nil {
			panic(err)
		}
		code := m.Run()
		if err := os.RemoveAll(work); err != nil {
			panic(err)
		}
		os.Exit(code)
	}
	atStep = func(step string) {
		if step == os.Getenv(killAtEnv) {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
	}
	switchChild := childChoose
	join := os.Getenv(scheduleEnv) == joinChild
	if os.Getenv(scheduleEnv) != "" {
		switchChild = func(dir string) (bool, error) {
			return ChooseActivation(context.Background(), dir, "nibiru-localnet-0", join, nil, func() (dbm.DB, error) {
				return dbm.NewDB("application", engine, dir)
			}, log.NewNopLogger(), nil)
		}
	}
	flat, err := switchChild(dir)
	if err == nil && flat {
		var db dbm.DB
		if db, err = OpenStore(dir, join, log.NewNopLogger()); err == nil {
			err = db.Close()
		}
	}
	fmt.Println("not killed:", flat, err)
	os.Exit(3)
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
func (n *node) runFlat() []string {
	db, err := OpenStore(n.dir, false, log.NewNopLogger())
	require.NoError(n.t, err)
	option, err := StoreOption(db, log.NewNopLogger())
	require.NoError(n.t, err)
	n.app = app.NewNibiruApp(log.NewNopLogger(), db, nil, true, sims.EmptyAppOptions{}, option)
	closeStore, err := CloseStore(n.app)
	require.NoError(n.t, err)
	n.blocks(1)
	state := n.state()
	require.NoError(n.t, closeStore())
	require.NoError(n.t, db.Close())
	return state
}
