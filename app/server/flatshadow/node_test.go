//go:build pebbledb

package flatshadow

import (
	"context"
	"encoding/binary"
	"fmt"
	"os"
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
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

const (
	switchAt    = 8
	killDirEnv  = "FLATSWITCH_TEST_DIR"
	killAtEnv   = "FLATSWITCH_TEST_KILL_AT"
	scheduleEnv = "FLATSWITCH_TEST_SCHEDULED"
	joinChild   = "join" // value of scheduleEnv for a new node with state sync
)

// childChoose switches at a height set by a staged test.
var childChoose func(dir string) (bool, error)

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
