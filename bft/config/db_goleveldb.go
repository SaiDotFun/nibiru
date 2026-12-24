package config

import (
	"os"
	"sync/atomic"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

// goLevelDB ends the process when a write fails. GoLevelDB only returns the
// error. The callers panic on it, but consensus recovers that panic, and the
// process then stays up without making blocks. A restart replays the last block.
type goLevelDB struct {
	dbm.DB
	logger log.Logger
	exit   func(code int)
	closed atomic.Bool // set before the database closes
}

func newGoLevelDB(db dbm.DB, logger log.Logger) *goLevelDB {
	return &goLevelDB{DB: db, logger: logger, exit: os.Exit}
}

// Close marks the start of an ordinary shutdown. Writes and iterators that are
// still running then fail with various errors, and none of them is a disk error.
func (db *goLevelDB) Close() error {
	db.closed.Store(true)
	return db.DB.Close()
}

// checkWrite ends the process on an error, except during an ordinary shutdown.
func (db *goLevelDB) checkWrite(err error) error {
	if err != nil && !db.closed.Load() {
		db.logger.Error("database write failed, stopping the process", "err", err)
		db.exit(1)
	}
	return err
}

func (db *goLevelDB) Set(key, value []byte) error {
	if len(key) == 0 || value == nil {
		return db.DB.Set(key, value) // refused before it reaches the database
	}
	return db.checkWrite(db.DB.Set(key, value))
}

func (db *goLevelDB) SetSync(key, value []byte) error {
	if len(key) == 0 || value == nil {
		return db.DB.SetSync(key, value)
	}
	return db.checkWrite(db.DB.SetSync(key, value))
}

func (db *goLevelDB) Delete(key []byte) error {
	if len(key) == 0 {
		return db.DB.Delete(key)
	}
	return db.checkWrite(db.DB.Delete(key))
}

func (db *goLevelDB) DeleteSync(key []byte) error {
	if len(key) == 0 {
		return db.DB.DeleteSync(key)
	}
	return db.checkWrite(db.DB.DeleteSync(key))
}

func (db *goLevelDB) NewBatch() dbm.Batch {
	return &goLevelDBBatch{Batch: db.DB.NewBatch(), db: db}
}

type goLevelDBBatch struct {
	dbm.Batch
	db   *goLevelDB
	done bool // written or closed, so another write is refused as misuse
}

func (b *goLevelDBBatch) Write() error     { return b.write(b.Batch.Write) }
func (b *goLevelDBBatch) WriteSync() error { return b.write(b.Batch.WriteSync) }

func (b *goLevelDBBatch) write(write func() error) error {
	if b.done {
		return write()
	}
	b.done = true
	return b.db.checkWrite(write())
}

func (b *goLevelDBBatch) Close() error {
	b.done = true
	return b.Batch.Close()
}

func (db *goLevelDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	return db.wrapIterator(db.DB.Iterator(start, end))
}

func (db *goLevelDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	return db.wrapIterator(db.DB.ReverseIterator(start, end))
}

// goLevelDBIterator returns a read error from Close, as the Pebble iterator does.
// The error ends the iteration early, and many callers only look at Close.
type goLevelDBIterator struct {
	dbm.Iterator
	db     *goLevelDB
	closed bool
}

func (db *goLevelDB) wrapIterator(it dbm.Iterator, err error) (dbm.Iterator, error) {
	if err != nil {
		return nil, err
	}
	return &goLevelDBIterator{Iterator: it, db: db}, nil
}

func (it *goLevelDBIterator) Close() error {
	if it.closed {
		return nil
	}
	it.closed = true
	readErr := it.Iterator.Error() // Close clears it
	if err := it.Iterator.Close(); err != nil {
		return err
	}
	if it.db.closed.Load() {
		return nil // an ordinary shutdown
	}
	return readErr
}
