// Package dbdetect identifies database engines and layouts from the files on
// disk. Configuration can disagree with the files, and an engine may accept
// another engine's directory: GoLevelDB opens a small Pebble database without
// an error and drops its log. Detection never opens the database for writing.
package dbdetect

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/cockroachdb/pebble"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Engine is a storage engine, spelled like the db_backend setting.
type Engine string

const (
	// None means the directory is missing or holds no database.
	None Engine = ""
	// GoLevelDB covers every LevelDB-format database, including cleveldb.
	GoLevelDB Engine = "goleveldb"
	PebbleDB  Engine = "pebbledb"
	RocksDB   Engine = "rocksdb"
)

// ErrUnrecognized means the files match no single supported engine.
var ErrUnrecognized = errors.New("unrecognized database files")

var (
	manifestName = regexp.MustCompile(`^MANIFEST-\d+$`)
	optionsName  = regexp.MustCompile(`^OPTIONS-\d+$`)
	// Files an engine creates before it has stored anything.
	incidentalName = regexp.MustCompile(`^(LOCK|LOG|LOG\.old.*|lost\+found)$`)
)

// DetectEngine reports which engine wrote the database directory dir.
func DetectEngine(dir string) (Engine, error) {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return None, nil
	}
	if err != nil {
		return None, err
	}
	var pebbleOptions, rocksOptions, manifest, ldb, other bool
	for _, entry := range entries {
		name := entry.Name()
		switch {
		case optionsName.MatchString(name):
			body, err := os.ReadFile(filepath.Join(dir, name))
			if err != nil {
				return None, err
			}
			// Pebble writes a rocksdb_version line too, for compatibility.
			if bytes.Contains(body, []byte("pebble_version=")) {
				pebbleOptions = true
			} else if bytes.Contains(body, []byte("rocksdb_version=")) {
				rocksOptions = true
			}
		case manifestName.MatchString(name):
			manifest = true
		case strings.HasSuffix(name, ".ldb"):
			ldb = true
		case !incidentalName.MatchString(name):
			other = true
		}
	}
	switch {
	case pebbleOptions && !rocksOptions && !ldb:
		return PebbleDB, nil
	case rocksOptions && !pebbleOptions && !ldb:
		return RocksDB, nil
	case manifest && !pebbleOptions && !rocksOptions:
		return GoLevelDB, nil
	case !manifest && !pebbleOptions && !rocksOptions && !ldb && !other:
		return None, nil
	}
	return None, fmt.Errorf("%w in %s", ErrUnrecognized, dir)
}

// Layout is how application.db arranges state.
type Layout string

const (
	LayoutEmpty Layout = "empty"
	// LayoutIAVL is rootmulti over IAVL trees, under the "s/" prefix.
	LayoutIAVL Layout = "iavl"
	// LayoutFlat is the flat store's record namespaces.
	LayoutFlat Layout = "flat"
)

// DetectLayout reports the layout of an application database that no process
// has open for writing.
func DetectLayout(dir string) (Layout, error) {
	engine, err := DetectEngine(dir)
	if err != nil {
		return "", err
	}
	var has func(start, end []byte) (bool, error)
	switch engine {
	case None:
		return LayoutEmpty, nil
	case GoLevelDB:
		db, err := leveldb.OpenFile(dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
		if err != nil {
			return "", err
		}
		defer db.Close()
		has = func(start, end []byte) (bool, error) {
			it := db.NewIterator(&util.Range{Start: start, Limit: end}, nil)
			defer it.Release()
			return it.Next(), it.Error()
		}
	case PebbleDB:
		db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true, Logger: quietLogger{}})
		if err != nil {
			return "", err
		}
		defer db.Close()
		has = func(start, end []byte) (bool, error) {
			it, err := db.NewIter(&pebble.IterOptions{LowerBound: start, UpperBound: end})
			if err != nil {
				return false, err
			}
			found := it.First()
			return found, errors.Join(it.Error(), it.Close())
		}
	default:
		return "", fmt.Errorf("cannot read the layout of a %s database in %s", engine, dir)
	}
	iavl, err := has([]byte("s/"), []byte("s0"))
	if err != nil {
		return "", err
	}
	flatRecords, err := has([]byte{flat.NSLive}, []byte{flat.NSMeta + 1})
	if err != nil {
		return "", err
	}
	switch {
	case iavl && flatRecords:
		return "", fmt.Errorf("%w: both IAVL and flat records in %s", ErrUnrecognized, dir)
	case iavl:
		return LayoutIAVL, nil
	case flatRecords:
		return LayoutFlat, nil
	}
	any, err := has(nil, nil)
	if err != nil {
		return "", err
	}
	if any {
		return "", fmt.Errorf("%w: no known layout in %s", ErrUnrecognized, dir)
	}
	return LayoutEmpty, nil
}

type quietLogger struct{}

func (quietLogger) Infof(string, ...any) {}

func (quietLogger) Fatalf(format string, args ...any) { panic(fmt.Sprintf(format, args...)) }
