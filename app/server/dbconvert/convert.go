// Package dbconvert moves a stopped node's GoLevelDB databases to Pebble.
//
// Every database is copied into a staging directory beside it and compared
// with its source record by record. Only when all copies are verified are the
// directories exchanged, and only then is the configuration updated. The
// originals stay on disk until a node has run on the converted databases, shut
// down cleanly and started again. A conversion killed at any point continues on the next
// start. Nothing outside the database directories, dbconvert.json and the two
// backend settings is written, so validator keys and signing state are safe.
package dbconvert

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb"
	"golang.org/x/sync/errgroup"

	"github.com/NibiruChain/nibiru/v2/app/server/dbdetect"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

const (
	stagingSuffix  = ".pebble-staging"
	originalSuffix = ".goleveldb-old"
	// Databases converted at the same time.
	parallel = 4
	// Free space to leave after the copies are written.
	reserveBytes = 256 << 20
)

// exchangeDirs is replaced in tests of systems without an atomic exchange.
var exchangeDirs = exchange

// checkpoint marks the points where tests kill the process.
var checkpoint = func(string) {}

// Options selects the databases of one node.
type Options struct {
	Home string
	// BFTDir holds the consensus databases. Empty leaves them alone, for an
	// application whose consensus engine runs in another process.
	BFTDir string
	Logger log.Logger
}

type database struct {
	name string // path relative to home, also the journal key
	path string // real directory, after symlinks
	bft  bool
}

func (d database) staging() string  { return d.path + stagingSuffix }
func (d database) original() string { return d.path + originalSuffix }

func (o Options) databases(skipOld bool) ([]database, error) {
	data := filepath.Join(o.Home, "data")
	dbs := []database{
		{path: filepath.Join(data, "application.db")},
		{path: filepath.Join(data, "evmindexer.db")},
		{path: filepath.Join(data, "snapshots", "metadata.db")},
	}
	if o.BFTDir != "" {
		for _, name := range []string{"blockstore", "state", "tx_index", "evidence", "event_search_v1"} {
			dbs = append(dbs, database{path: filepath.Join(o.BFTDir, name+".db"), bft: true})
		}
		if filepath.Clean(o.BFTDir) != data {
			// Reading the chain ID opens this path whatever db_dir says.
			dbs = append(dbs, database{path: filepath.Join(data, "blockstore.db"), bft: true})
		}
	}
	if skipOld {
		dbs = dbs[1:]
	}
	for i := range dbs {
		name, err := filepath.Rel(o.Home, dbs[i].path)
		if err != nil {
			return nil, err
		}
		dbs[i].name = name
		real, err := filepath.EvalSymlinks(dbs[i].path)
		if err == nil {
			dbs[i].path = real
		} else if !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
	}
	if skipOld {
		return dbs, nil
	}
	// On a node that runs on the flat store, application.db only answers heights
	// before the switch. One that cannot be converted must not stop the others.
	engine, unknown := dbdetect.DetectEngine(dbs[0].path)
	if unknown != nil || engine == dbdetect.RocksDB {
		if flat, err := flatshadow.OwnsStore(data); err != nil {
			return nil, err
		} else if flat {
			reason := "it uses RocksDB"
			if unknown != nil {
				reason = unknown.Error()
			}
			o.Logger.Error("not converting the old application database; heights before the switch cannot be served from it",
				"path", dbs[0].path, "reason", reason)
			return dbs[1:], nil
		}
	}
	return dbs, nil
}

// Run converts every GoLevelDB database to Pebble, or finishes a conversion
// that was interrupted. It does nothing when all databases are Pebble.
func Run(o Options) error {
	data := filepath.Join(o.Home, "data")
	if err := os.MkdirAll(data, 0o700); err != nil {
		return err
	}
	lock, err := vfs.Default.Lock(filepath.Join(data, "dbconvert.lock"))
	if err != nil {
		return fmt.Errorf("another database conversion is running: %w", err)
	}
	defer lock.Close()
	if err := checkPebbleBuild(data); err != nil {
		return err
	}
	dbs, err := o.databases(false)
	if err != nil {
		return err
	}
	if err := refuseUnsupported(dbs); err != nil {
		return err
	}
	st, _, err := loadState(o.Home)
	if err != nil {
		return err
	}
	if st.CleanStop {
		if err := removeOriginals(o, st, dbs); err != nil {
			return err
		}
	}

	var pending []database
	for _, db := range dbs {
		convert, err := settle(db, st.Databases[db.name])
		if err != nil {
			return err
		}
		if convert {
			pending = append(pending, db)
		}
	}
	if len(pending) == 0 {
		return nil
	}
	if err := convertAll(o, st, pending); err != nil {
		return fmt.Errorf("convert databases to Pebble: %w", err)
	}
	return nil
}

// checkPebbleBuild fails early if the node could not open converted databases.
func checkPebbleBuild(dir string) error {
	tmp, err := os.MkdirTemp(dir, "dbconvert-probe-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	db, err := dbm.NewDB("probe", dbm.PebbleDBBackend, tmp)
	if err != nil {
		return fmt.Errorf("this build cannot open Pebble databases (build tag pebbledb): %w", err)
	}
	return db.Close()
}

// refuseUnsupported checks every database before any of them is touched.
func refuseUnsupported(dbs []database) error {
	var rocks []string
	for _, db := range dbs {
		engine, err := dbdetect.DetectEngine(db.path)
		if err != nil {
			return fmt.Errorf("%s: %w; move it away or restore it from a snapshot", db.name, err)
		}
		if engine == dbdetect.RocksDB {
			rocks = append(rocks, db.path)
		}
	}
	if len(rocks) == 0 {
		return nil
	}
	return fmt.Errorf(`these databases use RocksDB, which this binary cannot open or convert:
  %s
Nothing was changed. To move this node to Pebble:
  1. Keep the node stopped. Keep the config directory and
     data/priv_validator_state.json exactly as they are.
  2. Move all of the node's *.db directories and data/wasm out of the data
     directory, including any that are not RocksDB.
  3. Set db_backend = "pebbledb" in config/config.toml and
     app-db-backend = "pebbledb" in config/app.toml.
  4. Restore a Pebble data snapshot without overwriting
     priv_validator_state.json, or enable state sync, then start the node`,
		strings.Join(rocks, "\n  "))
}

// removeOriginals deletes the GoLevelDB files that a completed conversion
// kept. The journal goes last, so an interrupted removal is repeated.
func removeOriginals(o Options, st *state, dbs []database) error {
	for _, db := range dbs {
		if st.Databases[db.name] == nil {
			continue
		}
		if _, err := os.Stat(db.original()); errors.Is(err, fs.ErrNotExist) {
			continue
		} else if err != nil {
			return err
		}
		engine, err := dbdetect.DetectEngine(db.path)
		if err != nil {
			return err
		}
		if engine != dbdetect.PebbleDB {
			return fmt.Errorf("%s is no longer the converted database; move %s away to continue", db.path, db.original())
		}
		o.Logger.Info("removing the original database", "path", db.original())
		if err := os.RemoveAll(db.original()); err != nil {
			return err
		}
		checkpoint("removed")
	}
	// Keep entries this run does not cover, such as consensus databases when
	// the application runs alone.
	st.CleanStop = false
	for _, db := range dbs {
		delete(st.Databases, db.name)
	}
	if len(st.Databases) > 0 {
		return st.save()
	}
	if err := os.Remove(st.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	return nil
}

// settle finishes an interrupted exchange, judging by the files on disk, and
// reports whether the database still needs converting.
func settle(db database, recorded *entry) (convert bool, err error) {
	live, err := dbdetect.DetectEngine(db.path)
	if err != nil {
		return false, err
	}
	hasOriginal := exists(db.original())
	switch live {
	case dbdetect.PebbleDB:
		swapped, err := holdsOriginal(db, recorded)
		if err != nil {
			return false, err
		}
		if swapped {
			return false, renameSynced(db.staging(), db.original())
		}
		return false, os.RemoveAll(db.staging())
	case dbdetect.GoLevelDB:
		if hasOriginal {
			return false, fmt.Errorf("both %s and %s hold GoLevelDB data; move away the one you do not want", db.path, db.original())
		}
		return true, nil
	}
	// No live database.
	if !hasOriginal {
		return false, os.RemoveAll(db.staging())
	}
	sum, _, err := fingerprint(db.original())
	if err != nil {
		return false, err
	}
	if recorded != nil && recorded.Verified && recorded.Source == sum && exists(db.staging()) {
		// Killed between the two renames used where exchange is unavailable.
		return false, renameSynced(db.staging(), db.path)
	}
	return false, fmt.Errorf("%s is missing but its original is in %s; rename one of them into place", db.path, db.original())
}

// holdsOriginal reports whether the staging path holds the original files: the
// process died after the exchange and before the original was renamed.
func holdsOriginal(db database, recorded *entry) (bool, error) {
	if recorded == nil || !recorded.Verified || !exists(db.staging()) {
		return false, nil
	}
	sum, _, err := fingerprint(db.staging())
	return sum == recorded.Source, err
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func renameSynced(from, to string) error {
	if err := os.Rename(from, to); err != nil {
		return err
	}
	return syncDir(filepath.Dir(to))
}

func convertAll(o Options, st *state, pending []database) error {
	sources := make([]*leveldb.DB, len(pending))
	// The sources stay open, and so locked, until every directory is exchanged.
	defer func() {
		for _, src := range sources {
			if src != nil {
				_ = src.Close()
			}
		}
	}()
	needs := map[uint64]*diskNeed{}
	for i, db := range pending {
		src, err := openSource(db.path)
		if err != nil {
			return err
		}
		sources[i] = src
		sum, size, err := fingerprint(db.path)
		if err != nil {
			return err
		}
		if e := st.Databases[db.name]; e == nil || e.Source != sum || !exists(db.staging()) {
			if err := os.RemoveAll(db.staging()); err != nil {
				return err
			}
			st.Databases[db.name] = &entry{Source: sum}
		}
		if err := addDiskNeed(needs, db, size); err != nil {
			return err
		}
	}
	if err := checkDisk(needs); err != nil {
		data := filepath.Join(o.Home, "data")
		if flat, flatErr := flatshadow.OwnsStore(data); flatErr == nil && flat && pending[0].name == filepath.Join("data", "application.db") {
			err = fmt.Errorf("%w; this node runs on the flat store, so %s can be moved away "+
				"if queries for heights before the switch are not needed", err, pending[0].path)
		}
		return err
	}
	if err := st.save(); err != nil {
		return err
	}

	var mu sync.Mutex // guards the journal
	var group errgroup.Group
	group.SetLimit(parallel)
	for i, db := range pending {
		e := st.Databases[db.name]
		if e.Verified {
			continue
		}
		group.Go(func() error {
			records, digest, err := stage(db, sources[i], o.Logger.With("database", db.name))
			if err != nil {
				return fmt.Errorf("%s: %w", db.name, err)
			}
			mu.Lock()
			defer mu.Unlock()
			e.Verified, e.Records, e.SHA256 = true, records, digest
			return st.save()
		})
	}
	if err := group.Wait(); err != nil {
		return err
	}
	checkpoint("verified")
	for _, db := range pending {
		if err := install(db); err != nil {
			return fmt.Errorf("install %s: %w", db.name, err)
		}
		o.Logger.Info("database now uses Pebble", "database", db.name, "original", db.original())
	}
	return nil
}

// stage builds and verifies the Pebble copy. A resumed copy that turns out not
// to match is discarded and made once more from the start.
func stage(db database, src *leveldb.DB, logger log.Logger) (records uint64, digest string, err error) {
	begin := time.Now()
	resumed := exists(db.staging())
	logger.Info("converting database from GoLevelDB to Pebble", "resumed", resumed)
	for {
		if err = copyRecords(src, db.staging(), logger); err == nil {
			records, digest, err = verifyRecords(src, db.staging(), logger)
		}
		if err == nil || !resumed || !errors.Is(err, errMismatch) {
			break
		}
		logger.Error("discarding a partial copy that does not match", "error", err.Error())
		if err := os.RemoveAll(db.staging()); err != nil {
			return 0, "", err
		}
		resumed = false
	}
	if err != nil {
		return 0, "", err
	}
	info, err := os.Stat(db.path)
	if err != nil {
		return 0, "", err
	}
	if err := os.Chmod(db.staging(), info.Mode().Perm()); err != nil {
		return 0, "", err
	}
	logger.Info("verified converted database", "records", records, "sha256", digest, "elapsed", time.Since(begin).String())
	return records, digest, errors.Join(syncDir(db.staging()), syncDir(filepath.Dir(db.path)))
}

// install puts the verified copy at the live path and keeps the original.
func install(db database) error {
	checkpoint("exchange")
	switch err := exchangeDirs(db.staging(), db.path); {
	case err == nil:
		if err := syncDir(filepath.Dir(db.path)); err != nil {
			return err
		}
		checkpoint("exchanged")
		return renameSynced(db.staging(), db.original())
	case errors.Is(err, errors.ErrUnsupported) || errors.Is(err, syscall.EINVAL):
		// This system or filesystem cannot exchange. settle completes the
		// second rename if the process dies in between.
		return installByRename(db)
	default:
		return err
	}
}

func installByRename(db database) error {
	if err := renameSynced(db.path, db.original()); err != nil {
		return err
	}
	checkpoint("renamed")
	return renameSynced(db.staging(), db.path)
}

type diskNeed struct {
	dir   string
	bytes int64
}

// addDiskNeed counts one copy against its filesystem. Both engines compress
// with Snappy, so a copy needs about as much space as its source.
func addDiskNeed(needs map[uint64]*diskNeed, db database, size uint64) error {
	dir := filepath.Dir(db.path)
	info, err := os.Stat(dir)
	if err != nil {
		return err
	}
	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot identify the filesystem of %s", dir)
	}
	child, err := os.Stat(db.path)
	if err != nil {
		return err
	}
	device, ok := child.Sys().(*syscall.Stat_t)
	if !ok {
		return fmt.Errorf("cannot identify the filesystem of %s", db.path)
	}
	mounted, err := mountRoot(db.path)
	if err != nil {
		return fmt.Errorf("check database mount %s: %w", db.path, err)
	}
	if device.Dev != stat.Dev || mounted {
		return fmt.Errorf("%s is a mount point and cannot be exchanged with its staged copy. Mount the parent directory instead", db.path)
	}
	need := needs[uint64(stat.Dev)]
	if need == nil {
		need = &diskNeed{dir: dir, bytes: reserveBytes}
		needs[uint64(stat.Dev)] = need
	}
	need.bytes += int64(size + size/20)
	if exists(db.staging()) {
		_, staged, err := fingerprint(db.staging())
		if err != nil {
			return err
		}
		need.bytes -= int64(min(staged, size))
	}
	return nil
}

func checkDisk(needs map[uint64]*diskNeed) error {
	for _, need := range needs {
		usage, err := vfs.Default.GetDiskUsage(need.dir)
		if err != nil {
			return err
		}
		if need.bytes > 0 && usage.AvailBytes < uint64(need.bytes) {
			return fmt.Errorf("not enough disk space in %s: the copies need %d MiB and %d MiB is free. "+
				"Nothing was changed. Free some space, or start without --%s to stay on GoLevelDB",
				need.dir, need.bytes>>20, usage.AvailBytes>>20, FlagConvert)
		}
	}
	return nil
}

// MarkCleanStop records that a node committed a block on the converted
// databases and shut down in order. The next start then removes the originals. Call it after the
// databases are closed. A node that crashes never gets here, so its originals
// survive any number of restarts.
func MarkCleanStop(home string) error {
	st, found, err := loadState(home)
	if err != nil || !found || st.CleanStop {
		return err
	}
	st.CleanStop = true
	return st.save()
}

// installing reports whether at least one database was already exchanged, in
// which case the node must finish the conversion before it can run.
func installing(dbs []database, st *state) (bool, error) {
	for _, db := range dbs {
		if st.Databases[db.name] == nil {
			continue
		}
		swapped, err := holdsOriginal(db, st.Databases[db.name])
		if err != nil || swapped || exists(db.original()) {
			return true, err
		}
	}
	return false, nil
}
