//go:build pebbledb

package dbconvert

import (
	"bytes"
	"errors"
	"fmt"
	"math/rand"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

const (
	killAtEnv   = "DBCONVERT_TEST_KILL_AT" // checkpoint name, colon, occurrence
	killHomeEnv = "DBCONVERT_TEST_HOME"
	renameEnv   = "DBCONVERT_TEST_RENAME"
)

// TestMain also serves as the process that the crash tests kill.
func TestMain(m *testing.M) {
	tableSize = 64 << 10
	home := os.Getenv(killHomeEnv)
	if home == "" {
		os.Exit(m.Run())
	}
	name, count, _ := strings.Cut(os.Getenv(killAtEnv), ":")
	left, err := strconv.Atoi(count)
	if err != nil {
		panic(err)
	}
	hits := make(chan struct{}, 1)
	hits <- struct{}{}
	checkpoint = func(at string) {
		if at != name {
			return
		}
		<-hits
		if left--; left == 0 {
			_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
			select {}
		}
		hits <- struct{}{}
	}
	if os.Getenv(renameEnv) != "" {
		exchangeDirs = func(_, _ string) error { return errors.ErrUnsupported }
	}
	if err := Run(options(home)); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(3)
	}
	os.Exit(0)
}

func options(home string) Options {
	return Options{Home: home, BFTDir: filepath.Join(home, "data"), Logger: log.NewNopLogger()}
}

type records map[string]string

var testDatabases = map[string]int{
	"application.db": 4000, "blockstore.db": 1500, "state.db": 300, "tx_index.db": 2000,
	"evidence.db": 0, "evmindexer.db": 50, "snapshots/metadata.db": 3, "event_search_v1.db": 20,
}

const (
	testConfig = "# node\nproxy_app = \"kvstore\"\n\n# engine choice\ndb_backend = \"goleveldb\" # inline\n\n[rpc]\nladdr = \"x\"\n"
	testApp    = "minimum-gas-prices = \"\"\napp-db-backend = \"\"\n\n[api]\nenable = false\n"
	testState  = `{"height":"42","round":0,"step":3}`
	testKey    = `{"address":"AA"}`
)

// newHome writes a node home whose databases all use GoLevelDB.
func newHome(t *testing.T) (string, map[string]records) {
	home := t.TempDir()
	for name, body := range map[string]string{
		"config/config.toml": testConfig, "config/app.toml": testApp,
		"config/priv_validator_key.json": testKey, "data/priv_validator_state.json": testState,
	} {
		path := filepath.Join(home, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(body), 0o600))
	}
	rng := rand.New(rand.NewSource(1))
	want := map[string]records{}
	for name, n := range testDatabases {
		want[name] = records{}
		for i := range n {
			value := make([]byte, rng.Intn(300)) // includes empty values
			rng.Read(value)
			want[name][fmt.Sprintf("k%x", rng.Int63()+int64(i))] = string(value)
		}
		writeLevel(t, filepath.Join(home, "data", name), want[name])
	}
	return home, want
}

func writeLevel(t *testing.T, dir string, recs records) {
	require.NoError(t, os.MkdirAll(filepath.Dir(dir), 0o755))
	db, err := leveldb.OpenFile(dir, nil)
	require.NoError(t, err)
	for k, v := range recs {
		require.NoError(t, db.Put([]byte(k), []byte(v), nil))
	}
	// A deleted record must not come back.
	require.NoError(t, db.Put([]byte("deleted"), []byte("x"), nil))
	require.NoError(t, db.Delete([]byte("deleted"), nil))
	require.NoError(t, db.Close())
}

func readPebble(t *testing.T, dir string) records {
	engine, err := dbdetect.DetectEngine(dir)
	require.NoError(t, err)
	require.Equal(t, dbdetect.PebbleDB, engine, dir)
	db, err := pebble.Open(dir, &pebble.Options{Logger: pebbleLogger{log.NewNopLogger()}})
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	it, err := db.NewIter(nil)
	require.NoError(t, err)
	got := records{}
	for ok := it.First(); ok; ok = it.Next() {
		got[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Close())
	return got
}

func requireConverted(t *testing.T, home string, want map[string]records) {
	for name, recs := range want {
		dir := filepath.Join(home, "data", name)
		require.Equal(t, recs, readPebble(t, dir), name)
		require.NoDirExists(t, dir+stagingSuffix)
	}
	requireFile(t, home, "data/priv_validator_state.json", testState)
	requireFile(t, home, "config/priv_validator_key.json", testKey)
}

func requireFile(t *testing.T, home, name, want string) {
	body, err := os.ReadFile(filepath.Join(home, name))
	require.NoError(t, err)
	require.Equal(t, want, string(body))
}

func requireOriginals(t *testing.T, home string, want map[string]records) {
	for name, recs := range want {
		db, err := openSource(filepath.Join(home, "data", name) + originalSuffix)
		require.NoError(t, err)
		n := 0
		it := db.NewIterator(nil, nil)
		for it.Next() {
			require.Equal(t, recs[string(it.Key())], string(it.Value()))
			n++
		}
		it.Release()
		require.Equal(t, len(recs), n, name)
		require.NoError(t, db.Close())
	}
}

func TestConvertAndCleanup(t *testing.T) {
	home, want := newHome(t)
	require.NoError(t, Run(options(home)))
	requireConverted(t, home, want)
	requireOriginals(t, home, want)

	// Starts that follow a crash keep the originals.
	require.NoError(t, Run(options(home)))
	requireOriginals(t, home, want)

	require.NoError(t, MarkCleanStop(home))
	require.NoError(t, Run(options(home)))
	requireConverted(t, home, want)
	for name := range want {
		require.NoDirExists(t, filepath.Join(home, "data", name)+originalSuffix)
	}
	require.NoFileExists(t, statePath(home))
	require.NoError(t, MarkCleanStop(home))
	require.NoFileExists(t, statePath(home))
}

func TestKillAndResume(t *testing.T) {
	for _, tc := range []struct {
		at     string
		rename bool
	}{
		{at: "ingest:1"}, {at: "ingest:7"}, {at: "ingest:20"},
		{at: "verified:1"},
		{at: "exchange:1"}, {at: "exchanged:1"}, {at: "exchanged:4"}, {at: "exchange:8"}, {at: "exchanged:8"},
		{at: "renamed:1", rename: true}, {at: "renamed:5", rename: true},
	} {
		t.Run(fmt.Sprintf("%s rename=%v", tc.at, tc.rename), func(t *testing.T) {
			t.Parallel()
			home, want := newHome(t)
			killAt(t, home, tc.at, tc.rename)
			require.NoError(t, Run(options(home)))
			requireConverted(t, home, want)
			requireOriginals(t, home, want)
		})
	}
	t.Run("removed:3", func(t *testing.T) {
		home, want := newHome(t)
		require.NoError(t, Run(options(home)))
		require.NoError(t, MarkCleanStop(home))
		killAt(t, home, "removed:3", false)
		require.NoError(t, Run(options(home)))
		requireConverted(t, home, want)
		require.NoDirExists(t, filepath.Join(home, "data", "application.db")+originalSuffix)
		require.NoFileExists(t, statePath(home))
	})
}

func killAt(t *testing.T, home, at string, rename bool) {
	cmd := exec.Command(os.Args[0])
	cmd.Env = []string{killHomeEnv + "=" + home, killAtEnv + "=" + at, "TMPDIR=" + t.TempDir()}
	if rename {
		cmd.Env = append(cmd.Env, renameEnv+"=1")
	}
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit, "%s", out)
	require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal(), "%s", out)
}

// A source that changed after an interrupted copy must not keep stale records.
func TestSourceChangedBetweenRuns(t *testing.T) {
	home, want := newHome(t)
	killAt(t, home, "verified:1", false)
	db, err := leveldb.OpenFile(filepath.Join(home, "data", "application.db"), nil)
	require.NoError(t, err)
	require.NoError(t, db.Put([]byte("a-first"), []byte("new"), nil))
	require.NoError(t, db.Close())
	want["application.db"]["a-first"] = "new"
	require.NoError(t, Run(options(home)))
	requireConverted(t, home, want)
}

func TestCorruptCopyIsRebuiltOrRejected(t *testing.T) {
	src := filepath.Join(t.TempDir(), "application.db")
	writeLevel(t, src, records{"a": "1", "b": "2", "c": "3"})
	db := database{name: "application.db", path: src}
	partial, err := pebble.Open(db.staging(), &pebble.Options{Logger: pebbleLogger{log.NewNopLogger()}})
	require.NoError(t, err)
	require.NoError(t, partial.Set([]byte("a"), []byte("wrong"), nil))
	require.NoError(t, partial.Set([]byte("b"), []byte("2"), nil))
	require.NoError(t, partial.Close())

	level, err := openSource(src)
	require.NoError(t, err)
	defer level.Close()
	_, _, err = verifyRecords(level, db.staging(), log.NewNopLogger())
	require.ErrorIs(t, err, errMismatch)
	n, digest, err := stage(db, level, log.NewNopLogger())
	require.NoError(t, err)
	require.EqualValues(t, 3, n)
	require.Len(t, digest, 64)
	require.Equal(t, records{"a": "1", "b": "2", "c": "3"}, readPebble(t, db.staging()))
}

func TestRefusals(t *testing.T) {
	untouched := func(t *testing.T, home string) {
		engine, err := dbdetect.DetectEngine(filepath.Join(home, "data", "application.db"))
		require.NoError(t, err)
		require.Equal(t, dbdetect.GoLevelDB, engine)
		require.NoFileExists(t, statePath(home))
	}
	t.Run("rocksdb", func(t *testing.T) {
		home, _ := newHome(t)
		dir := filepath.Join(home, "data", "tx_index.db")
		require.NoError(t, os.RemoveAll(dir))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		require.NoError(t, os.WriteFile(filepath.Join(dir, "OPTIONS-000007"), []byte("rocksdb_version=8.1.1"), 0o600))
		err := Run(options(home))
		require.ErrorContains(t, err, "RocksDB")
		require.ErrorContains(t, err, dir)
		require.ErrorContains(t, err, "priv_validator_state.json")
		untouched(t, home)
	})
	t.Run("in use", func(t *testing.T) {
		home, _ := newHome(t)
		db, err := leveldb.OpenFile(filepath.Join(home, "data", "state.db"), nil)
		require.NoError(t, err)
		defer db.Close()
		require.ErrorContains(t, Run(options(home)), "another process")
		untouched(t, home)
	})
	t.Run("disk", func(t *testing.T) {
		err := checkDisk(map[uint64]*diskNeed{1: {dir: t.TempDir(), bytes: 1 << 60}})
		require.ErrorContains(t, err, "not enough disk space")
	})
	t.Run("restored over a conversion", func(t *testing.T) {
		home, want := newHome(t)
		require.NoError(t, Run(options(home)))
		dir := filepath.Join(home, "data", "application.db")
		require.NoError(t, os.RemoveAll(dir))
		writeLevel(t, dir, want["application.db"])
		require.ErrorContains(t, Run(options(home)), "move away")
	})
}

func TestSymlinkedDatabase(t *testing.T) {
	home, want := newHome(t)
	link := filepath.Join(home, "data", "application.db")
	real := filepath.Join(t.TempDir(), "volume.db")
	require.NoError(t, exec.Command("mv", link, real).Run())
	require.NoError(t, os.Symlink(real, link))
	require.NoError(t, Run(options(home)))
	requireConverted(t, home, want)
	info, err := os.Lstat(link)
	require.NoError(t, err)
	require.NotZero(t, info.Mode()&os.ModeSymlink)
	require.DirExists(t, real+originalSuffix)
}

func serverContext(home string, convert bool) *sdkserver.Context {
	ctx := sdkserver.NewDefaultContext()
	ctx.Logger = log.NewNopLogger()
	ctx.Config.SetRoot(home)
	ctx.Config.DBBackend = "goleveldb"
	ctx.Viper.Set("home", home)
	ctx.Viper.Set(bftBackendKey, "goleveldb")
	ctx.Viper.Set(FlagConvert, convert)
	return ctx
}

func TestBeforeStart(t *testing.T) {
	home, want := newHome(t)

	// Off by default: nothing changes.
	ctx := serverContext(home, false)
	require.NoError(t, BeforeStart(ctx, true))
	require.NoFileExists(t, statePath(home))
	require.Equal(t, "goleveldb", ctx.Config.DBBackend)

	// A copy that was never exchanged does not force a conversion either.
	killAt(t, home, "verified:1", false)
	require.NoError(t, BeforeStart(serverContext(home, false), true))
	engine, err := dbdetect.DetectEngine(filepath.Join(home, "data", "state.db"))
	require.NoError(t, err)
	require.Equal(t, dbdetect.GoLevelDB, engine)

	// Once one database is exchanged, the rest must follow.
	killAt(t, home, "exchanged:2", false)
	ctx = serverContext(home, false)
	require.NoError(t, BeforeStart(ctx, true))
	requireConverted(t, home, want)
	require.Equal(t, "pebbledb", ctx.Config.DBBackend)
	require.EqualValues(t, "pebbledb", sdkserver.GetAppDBBackend(ctx.Viper))
	requireFile(t, home, "config/config.toml", strings.Replace(testConfig, `"goleveldb"`, `"pebbledb"`, 1))
	requireFile(t, home, "config/app.toml", strings.Replace(testApp, `app-db-backend = ""`, `app-db-backend = "pebbledb"`, 1))
}

func TestBeforeStartUsesExistingEngine(t *testing.T) {
	home, _ := newHome(t)
	var logs bytes.Buffer
	ctx := serverContext(home, false)
	ctx.Logger = log.NewTMJSONLoggerNoTS(&logs)
	ctx.Viper.Set(appBackendKey, "pebbledb")
	require.NoError(t, BeforeStart(ctx, true))
	require.EqualValues(t, "goleveldb", sdkserver.GetAppDBBackend(ctx.Viper))
	require.Contains(t, logs.String(), "WARNING")
	require.Contains(t, logs.String(), appBackendKey)
	require.NotContains(t, logs.String(), "evmindexer")
	require.NoFileExists(t, statePath(home))

	require.NoError(t, Run(options(home)))
	require.NoError(t, MarkCleanStop(home))
	require.NoError(t, Run(options(home)))
	ctx = serverContext(home, false)
	require.NoError(t, BeforeStart(ctx, true))
	require.Equal(t, "pebbledb", ctx.Config.DBBackend)
	require.Equal(t, "pebbledb", ctx.Viper.GetString(bftBackendKey))
	require.EqualValues(t, "pebbledb", sdkserver.GetAppDBBackend(ctx.Viper))
	requireFile(t, home, "config/config.toml", testConfig)
	requireFile(t, home, "config/app.toml", testApp)

	// The index uses its own engine while the other databases stay on Pebble.
	index := filepath.Join(home, "data", "tx_index.db")
	require.NoError(t, os.RemoveAll(index))
	writeLevel(t, index, records{"a": "b"})
	ctx = serverContext(home, false)
	require.NoError(t, BeforeStart(ctx, true))
	require.Equal(t, "pebbledb", ctx.Config.DBBackend)
	require.Equal(t, dbm.GoLevelDBBackend, ctx.Config.BackendFor("tx_index"))
	require.Equal(t, dbm.PebbleDBBackend, ctx.Config.BackendFor("state"))
	db, err := cmtcfg.DefaultDBProvider(&cmtcfg.DBContext{ID: "tx_index", Config: ctx.Config})
	require.NoError(t, err)
	value, err := db.Get([]byte("a"))
	require.NoError(t, err)
	require.Equal(t, []byte("b"), value)
	require.NoError(t, db.Close())
	ctx = serverContext(home, false)
	ctx.Config.TxIndex.Indexer = "null"
	require.NoError(t, BeforeStart(ctx, true))
	require.Equal(t, "pebbledb", ctx.Config.DBBackend)
}

func TestBeforeStartAuxiliaryDatabases(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, "data")
	writeLevel(t, filepath.Join(data, "application.db"), records{"key": "old"})
	writeLevel(t, filepath.Join(data, "blockstore.db"), records{"key": "block"})
	for _, name := range []string{"evidence", "snapshots/metadata", "evmindexer"} {
		dir := filepath.Join(data, filepath.Dir(name))
		require.NoError(t, os.MkdirAll(dir, 0o755))
		db, err := dbm.NewDB(filepath.Base(name), dbm.PebbleDBBackend, dir)
		require.NoError(t, err)
		require.NoError(t, db.SetSync([]byte("key"), []byte(name)))
		require.NoError(t, db.Close())
	}

	for _, flat := range []bool{false, true} {
		if flat {
			markFlat(t, home)
		}
		ctx := serverContext(home, false)
		ctx.Viper.Set("json-rpc.enable-indexer", true)
		require.NoError(t, BeforeStart(ctx, true))
		require.Equal(t, dbm.GoLevelDBBackend, sdkserver.GetAppDBBackend(ctx.Viper))
		require.Equal(t, dbm.GoLevelDBBackend, ctx.Config.BackendFor("blockstore"))
		for _, name := range []string{"evidence", "snapshots/metadata", "evmindexer"} {
			backend := sdkserver.AppDBBackendFor(ctx.Viper, filepath.Base(name))
			if name == "evidence" {
				backend = ctx.Config.BackendFor(name)
			}
			require.Equal(t, dbm.PebbleDBBackend, backend)
			db, err := dbm.NewDB(filepath.Base(name), backend, filepath.Join(data, filepath.Dir(name)))
			require.NoError(t, err)
			value, err := db.Get([]byte("key"))
			require.NoError(t, err)
			require.Equal(t, name, string(value))
			require.NoError(t, db.Close())
		}
	}

	// An inactive index need not be readable.
	require.NoError(t, os.WriteFile(filepath.Join(data, "evmindexer.db", "000099.ldb"), nil, 0o600))
	ctx := serverContext(home, false)
	ctx.Viper.Set("json-rpc.enable-indexer", true)
	require.ErrorIs(t, BeforeStart(ctx, true), dbdetect.ErrUnrecognized)
	require.NoError(t, BeforeStart(ctx, false))
	ctx.Viper.Set("grpc-only", true)
	require.NoError(t, BeforeStart(ctx, true))
}

func TestBeforeStartIndependentEngines(t *testing.T) {
	home := t.TempDir()
	data := filepath.Join(home, "data")
	writeLevel(t, filepath.Join(data, "application.db"), records{"k": "app"})
	blocks, err := dbm.NewDB("blockstore", dbm.PebbleDBBackend, data)
	require.NoError(t, err)
	require.NoError(t, blocks.SetSync([]byte("k"), []byte("block")))
	require.NoError(t, blocks.Close())

	// The app inherited goleveldb. It must not follow the corrected BFT setting.
	for range 2 {
		ctx := serverContext(home, false)
		require.NoError(t, BeforeStart(ctx, true))
		require.Equal(t, "pebbledb", ctx.Config.DBBackend)
		require.EqualValues(t, "goleveldb", sdkserver.GetAppDBBackend(ctx.Viper))
		for name, backend := range map[string]dbm.BackendType{
			"application": sdkserver.GetAppDBBackend(ctx.Viper),
			"blockstore":  dbm.BackendType(ctx.Config.DBBackend),
		} {
			db, err := dbm.NewDB(name, backend, data)
			require.NoError(t, err)
			value, err := db.Get([]byte("k"))
			require.NoError(t, err)
			require.Equal(t, map[string]string{"application": "app", "blockstore": "block"}[name], string(value))
			require.NoError(t, db.Close())
		}
	}

	// Conflicting engine markers in one directory are ambiguous.
	require.NoError(t, os.WriteFile(filepath.Join(data, "blockstore.db", "000099.ldb"), nil, 0o600))
	ctx := serverContext(home, false)
	require.ErrorIs(t, BeforeStart(ctx, true), dbdetect.ErrUnrecognized)
	require.NoError(t, BeforeStart(ctx, false))
}

// Without an embedded consensus engine, its databases belong to another process.
func TestBeforeStartApplicationOnly(t *testing.T) {
	home, want := newHome(t)
	require.NoError(t, BeforeStart(serverContext(home, true), false))
	require.Equal(t, want["application.db"], readPebble(t, filepath.Join(home, "data", "application.db")))
	engine, err := dbdetect.DetectEngine(filepath.Join(home, "data", "blockstore.db"))
	require.NoError(t, err)
	require.Equal(t, dbdetect.GoLevelDB, engine)
	requireFile(t, home, "config/config.toml", testConfig)
}

func TestSetTopLevelString(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.toml")
	for _, tc := range []struct{ body, want string }{
		{"a = 1\nkey='x' # why\n[s]\nkey = \"keep\"\n", "a = 1\nkey = \"new\" # why\n[s]\nkey = \"keep\"\n"},
		{"a = 1\n[s]\nkey = \"keep\"\n", "key = \"new\"\na = 1\n[s]\nkey = \"keep\"\n"},
		{"key = \"new\"", "key = \"new\""},
	} {
		require.NoError(t, os.WriteFile(path, []byte(tc.body), 0o640))
		require.NoError(t, setTopLevelString(path, "key", "new"))
		body, err := os.ReadFile(path)
		require.NoError(t, err)
		require.Equal(t, tc.want, string(body))
	}
	info, err := os.Stat(path)
	require.NoError(t, err)
	require.EqualValues(t, 0o640, info.Mode().Perm())
	require.NoError(t, setTopLevelString(path+".missing", "key", "new"))
	require.NoFileExists(t, path+".missing")
}

func TestDatabaseMount(t *testing.T) {
	needs := map[uint64]*diskNeed{}
	require.NoError(t, addDiskNeed(needs, database{path: t.TempDir()}, 1))
	var parent, child syscall.Stat_t
	if syscall.Stat("/dev", &parent) != nil || syscall.Stat("/dev/shm", &child) != nil || parent.Dev == child.Dev {
		t.Skip("requires /dev/shm on a separate filesystem")
	}
	require.ErrorContains(t, addDiskNeed(needs, database{path: "/dev/shm"}, 1), "mount point")
}
