//go:build pebbledb

package server

import (
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"sync"
	"syscall"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app/server/dbconvert"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// lockedStore lets the test commit without a request, while the server reads the
// height.
type lockedStore struct {
	storetypes.CommitMultiStore
	mu sync.Mutex
}

func (s *lockedStore) Commit() storetypes.CommitID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CommitMultiStore.Commit()
}

func (s *lockedStore) LastCommitID() storetypes.CommitID {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.CommitMultiStore.LastCommitID()
}

// storeApp is an application with one store and no modules.
type storeApp struct {
	types.Application
	store storetypes.CommitMultiStore
}

func (a storeApp) ABCIServer() abci.Application                  { return abci.NewBaseApplication() }
func (a storeApp) CommitMultiStore() storetypes.CommitMultiStore { return a.store }
func (a storeApp) Close() error                                  { return nil }

// runStandAlone starts the application without consensus, commits blocks, and
// stops it with SIGTERM.
func runStandAlone(t *testing.T, home string, blocks int) {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	ctx.Config.SetRoot(home)
	ctx.Viper.Set(flags.FlagHome, home)
	socket := filepath.Join(t.TempDir(), "abci.sock")
	ctx.Viper.Set(Address, "unix://"+socket)
	ctx.Viper.Set(Transport, "socket")
	ctx.Viper.Set(sdkserver.FlagMinGasPrices, "0unibi")
	require.NoError(t, dbconvert.BeforeStart(ctx, false))

	key := storetypes.NewKVStoreKey("main")
	apps := make(chan storeApp, 1)
	done := make(chan error, 1)
	go func() {
		done <- startStandAlone(ctx, StartOptions{AppCreator: func(
			logger log.Logger, db dbm.DB, _ io.Writer, _ types.AppOptions,
		) types.Application {
			app := storeApp{store: &lockedStore{CommitMultiStore: rootmulti.NewStore(db, logger)}}
			app.store.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
			if err := app.store.LoadLatestVersion(); err != nil {
				panic(err)
			}
			apps <- app
			return app
		}})
	}()
	for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(10 * time.Millisecond) {
		if conn, err := net.Dial("unix", socket); err == nil {
			require.NoError(t, conn.Close())
			break
		}
		select {
		case err := <-done:
			require.FailNow(t, "the application did not start", "%v", err)
		default:
			require.True(t, time.Now().Before(deadline), "the application did not listen")
		}
	}
	app := <-apps
	for i := range blocks {
		app.store.GetCommitKVStore(key).Set([]byte{byte(i)}, []byte("value"))
		app.store.Commit()
	}

	// The handler may not be registered yet, so repeat the signal.
	for {
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGTERM))
		select {
		case err := <-done:
			require.Equal(t, sdkserver.ErrorCode{Code: 128 + int(syscall.SIGTERM)}, err)
			return
		case <-time.After(50 * time.Millisecond):
		}
	}
}

func TestStandAloneRemovesTheOriginalsAfterACleanStop(t *testing.T) {
	// Without a handler, a SIGTERM would end the test process.
	caught := make(chan os.Signal, 1)
	signal.Notify(caught, syscall.SIGTERM)
	defer signal.Stop(caught)

	home := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(home, "config"), 0o755))
	db, err := dbm.NewDB("application", dbm.GoLevelDBBackend, filepath.Join(home, "data"))
	require.NoError(t, err)
	require.NoError(t, db.Set([]byte("k"), []byte("v")))
	require.NoError(t, db.Close())
	require.NoError(t, dbconvert.Run(dbconvert.Options{Home: home, Logger: log.NewNopLogger()}))
	original := filepath.Join(home, "data", "application.db.goleveldb-old")

	runStandAlone(t, home, 0)
	runStandAlone(t, home, 1) // the stop without a block did not count
	require.DirExists(t, original)
	runStandAlone(t, home, 0)
	require.NoDirExists(t, original)
}

func TestRecordCleanStopNeedsASignal(t *testing.T) {
	home := t.TempDir()
	// A state file that cannot be read shows whether it was opened.
	require.NoError(t, os.MkdirAll(filepath.Join(home, "data", "dbconvert.json"), 0o755))
	logger := &countErrors{Logger: log.NewNopLogger()}
	recordCleanStop(logger, home, errors.New("crashed"), true)
	recordCleanStop(logger, home, nil, true)
	recordCleanStop(logger, home, sdkserver.ErrorCode{Code: 143}, false)
	require.Zero(t, logger.n)
	recordCleanStop(logger, home, sdkserver.ErrorCode{Code: 143}, true)
	require.Equal(t, 1, logger.n)
}

type countErrors struct {
	log.Logger
	n int
}

func (l *countErrors) Error(string, ...any) { l.n++ }

// The node can reach the switch height before startup has finished.
func TestASwitchThatIsAlreadyDueStopsTheNode(t *testing.T) {
	switchDue := make(chan struct{})
	failed := errors.New("the handshake failed")
	require.Equal(t, failed, orSwitch(switchDue, failed))
	close(switchDue)
	require.Equal(t, sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}, orSwitch(switchDue, failed))
	require.Equal(t, flatshadow.SwitchExitCode, waitForStop(switchDue, nil).Code)

	// Only the switch is an exit code of the process. Signals exit with 0.
	require.Equal(t, sdkserver.ErrorCode{Code: 75}, exitError(sdkserver.ErrorCode{Code: 75}))
	require.NoError(t, exitError(sdkserver.ErrorCode{Code: 143}))
	require.NoError(t, exitError(nil))
	require.ErrorContains(t, exitError(errors.New("crashed")), "crashed")
}

func TestStopSignalDuringStartup(t *testing.T) {
	sigs := make(chan os.Signal, 1)
	sigs <- syscall.SIGTERM
	require.Equal(t, 128+int(syscall.SIGTERM), waitForStop(nil, sigs).Code)
}

// A stop that hangs must not leave the node up without making blocks.
func TestTheSwitchEndsAProcessThatDoesNotStop(t *testing.T) {
	switchDue, code := make(chan struct{}), make(chan int, 1)
	stopForSwitch(switchDue, 50*time.Millisecond, func(c int) { code <- c }, log.NewNopLogger())
	select {
	case <-switchDue:
	default:
		t.Fatal("the stop was not requested at once")
	}
	require.Empty(t, code, "it has time to stop in order")
	select {
	case got := <-code:
		require.Equal(t, flatshadow.SwitchExitCode, got)
	case <-time.After(10 * time.Second):
		t.Fatal("the process stays up")
	}
}
