// Package flatshadow moves a node from IAVL to the flat store at the height of
// a committed upgrade plan. ChooseActivation reads the plan from the stopped
// application.db, imports the last IAVL height, checks the import, and records
// the switch. It repairs a late, missing or damaged copy by itself.
//
// Files named staged*.go need the build tag nibiru_flat_staged. They hold the
// localnet trials that copy the state beside a running node and switch at a
// height given by a flag.
package flatshadow

import (
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Flag turns the shadow copy on.
const Flag = "flat-shadow"

// Names under the data directory.
const (
	flatName       = "flat"
	checkpointName = "flat-source"
	compareName    = "flat-compare"
	discardedName  = "flat-discarded"
	damagedName    = "flat-damaged" // the operator renames a damaged store to it
	journalDir     = "flat-journal.db"
	ownedFile      = "flat-shadow.owned"
)

// App is what the shadow needs from the running application.
type App interface{ GetBaseApp() *baseapp.BaseApp }

// pebbleBacked is a cometbft-db database that exposes its Pebble instance.
type pebbleBacked interface{ DB() *pebble.DB }

// Shadow is the flat copy in a data directory, while IAVL still owns the node.
type Shadow struct {
	scheduled   bool // Automatic imports handle rejected copies without operator intervention.
	firstImport func(int64) (bool, error)
	tip         ConsensusTip
	checkSource func(int64, []byte) error
	dataDir     string
	logger      log.Logger
	keys        []types.StoreKey
	pruning     func(*multi.Store)
	staged      // empty in an ordinary build
}

// Headroom for WAL, metadata and concurrent flushes. The actual record
// bytes are charged separately before each import batch is written.
const importReserve = 256 << 20

var errLowDisk = errors.New("not enough free disk space for the flat copy")

// openPebble is set in builds that support Pebble.
var openPebble func(name, dir string, opts *pebble.Options) (dbm.DB, error)

func (s *Shadow) path(name string) string { return filepath.Join(s.dataDir, name+".db") }

// claim marks the flat database as a copy that may be discarded, before it is
// created. Without the mark it can be a node's only state. OpenStore removes
// the mark, and nothing else does.
func (s *Shadow) claim() error {
	owned, err := s.owned()
	if err != nil {
		return err
	}
	if owned {
		// A crash can leave the mark on a node that has just switched.
		if recorded, err := s.recorded(); err != nil {
			return err
		} else if recorded != 0 {
			return fmt.Errorf("--%s: %s is this node's state since height %d", Flag, s.path(flatName), recorded)
		}
		return nil
	}
	if exists, err := exists(s.path(flatName)); err != nil {
		return err
	} else if exists {
		if !s.scheduled {
			return fmt.Errorf("--%s did not create %s, which may be this node's state; move it away first", Flag, s.path(flatName))
		}
		return fmt.Errorf("no ownership marker for %s, which may be this node's state", s.path(flatName))
	}
	if err := os.WriteFile(filepath.Join(s.dataDir, ownedFile), nil, 0o600); err != nil {
		return err
	}
	return syncDir(s.dataDir)
}

func (s *Shadow) owned() (bool, error) { return exists(filepath.Join(s.dataDir, ownedFile)) }

func exists(path string) (bool, error) {
	_, err := os.Stat(path)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return err == nil, err
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// discard deletes the copy. It renames the copy first, because every start reads
// flat.db and a half-deleted one would stop a node that is on IAVL.
func (s *Shadow) discard() error {
	// claim has seen that no switch is recorded, and none can be while the
	// application runs. Look at the marks again, because this cannot be undone.
	if owned, err := s.owned(); err != nil {
		return err
	} else if used, err := exists(filepath.Join(s.dataDir, usedFile)); err != nil {
		return err
	} else if recovering, err := s.recovering(); err != nil {
		return err
	} else if !owned || used && !recovering {
		return fmt.Errorf("%s is not a copy that may be deleted", s.path(flatName))
	}
	return s.removeOwnedCopy()
}

// removeOwnedCopy requires the caller to verify that the database is an
// owned copy and has never taken over as the node's live store.
func (s *Shadow) removeOwnedCopy() error {
	if err := os.RemoveAll(s.path(discardedName)); err != nil {
		return err
	}
	if err := os.Rename(s.path(flatName), s.path(discardedName)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := syncDir(s.dataDir); err != nil {
		return err
	}
	atStep("discarding")
	return errors.Join(os.RemoveAll(s.path(discardedName)), os.RemoveAll(s.path(checkpointName)))
}

// latestHeight is 0 if db has no commit.
func latestHeight(db dbm.DB) (int64, error) {
	latest, err := db.Get(history.LatestKey())
	if err != nil || latest == nil {
		return 0, err
	}
	if len(latest) != 8 {
		return 0, fmt.Errorf("%w: latest height", flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(latest)), nil
}

func (s *Shadow) openFlat() (dbm.DB, *pebble.DB, error) {
	db, err := s.open(flatName)
	if err != nil {
		return nil, nil, err
	}
	return db, db.(pebbleBacked).DB(), nil
}

func (s *Shadow) load(db *pebble.DB) (*multi.Store, error) {
	store := multi.NewStore(db, s.logger)
	for _, key := range s.keys {
		store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
	}
	s.pruning(store)
	if err := store.LoadLatestVersion(); err != nil {
		return nil, errors.Join(err, store.Close())
	}
	return store, nil
}

// checkFree fails if a disk that the copy writes to has less than need left.
func (s *Shadow) checkFree(need uint64) error {
	for _, dir := range []string{s.dataDir, s.path(flatName)} {
		if err := checkFreeAt(dir, need); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	return nil
}

func checkFreeAt(dir string, need uint64) error {
	usage, err := vfs.Default.GetDiskUsage(dir)
	if err != nil {
		return err
	}
	if usage.AvailBytes < need {
		return fmt.Errorf("%w: %d MiB is free in %s and it needs %d MiB",
			errLowDisk, usage.AvailBytes>>20, dir, need>>20)
	}
	return nil
}
