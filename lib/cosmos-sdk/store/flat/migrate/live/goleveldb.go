package live

import (
	"bytes"
	"errors"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/iterator"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"
)

// GoLevelDBSnapshot returns a view of db that later writes do not change, so
// Import can read it while the node commits and prunes. GoLevelDB cannot keep
// such a view on disk: it ends with the process, and an import that was
// interrupted has to start over in an empty database.
//
// Until release is called, compaction keeps what the node overwrites or deletes.
// Call it after Import has returned and before db closes.
func GoLevelDBSnapshot(db *leveldb.DB) (src Source, release func(), err error) {
	snapshot, err := db.GetSnapshot()
	if err != nil {
		return nil, nil, err
	}
	return levelSource{snapshot}, snapshot.Release, nil
}

type levelSource struct{ snapshot *leveldb.Snapshot }

func (s levelSource) Get(key []byte) ([]byte, error) {
	value, err := s.snapshot.Get(key, nil)
	if errors.Is(err, leveldb.ErrNotFound) {
		return nil, nil
	}
	return value, err
}

// Iterator leaves the node's block cache alone, because a scan of the whole
// state would empty it.
func (s levelSource) Iterator(start, end []byte) (dbm.Iterator, error) {
	it := s.snapshot.NewIterator(&util.Range{Start: start, Limit: end}, &opt.ReadOptions{DontFillCache: true})
	it.First()
	return &levelIterator{Iterator: it, start: start, end: end}, nil
}

// levelIterator copies keys and values, which GoLevelDB reuses.
type levelIterator struct {
	iterator.Iterator
	start, end []byte
}

func (i *levelIterator) Domain() (start, end []byte) { return i.start, i.end }
func (i *levelIterator) Key() []byte                 { return bytes.Clone(i.Iterator.Key()) }
func (i *levelIterator) Value() []byte               { return bytes.Clone(i.Iterator.Value()) }
func (i *levelIterator) Next()                       { i.Iterator.Next() }

func (i *levelIterator) Close() error {
	i.Release()
	return nil
}
