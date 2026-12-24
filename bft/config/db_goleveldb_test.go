package config

import (
	"bytes"
	"errors"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

var (
	errDisk = errors.New("input/output error")
	// A large batch gets an error like this when the database closes under it.
	errAfterClose = errors.New("transaction already closed")
)

// fakeDB is a memory database. While err is set, writes and iterators return it.
type fakeDB struct {
	dbm.DB
	err error
}

// write returns the error first, because MemDB blocks while an iterator is open.
func (db *fakeDB) write(inner func() error) error {
	if db.err != nil {
		return db.err
	}
	return inner()
}

func (db *fakeDB) Set(k, v []byte) error {
	return db.write(func() error { return db.DB.Set(k, v) })
}

func (db *fakeDB) SetSync(k, v []byte) error {
	return db.write(func() error { return db.DB.SetSync(k, v) })
}

func (db *fakeDB) Delete(k []byte) error {
	return db.write(func() error { return db.DB.Delete(k) })
}

func (db *fakeDB) DeleteSync(k []byte) error {
	return db.write(func() error { return db.DB.DeleteSync(k) })
}

func (db *fakeDB) NewBatch() dbm.Batch { return &fakeBatch{db.DB.NewBatch(), db} }

func (db *fakeDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	it, err := db.DB.Iterator(start, end)
	return &fakeIterator{it, db}, err
}

func (db *fakeDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	it, err := db.DB.ReverseIterator(start, end)
	return &fakeIterator{it, db}, err
}

type fakeBatch struct {
	dbm.Batch
	db *fakeDB
}

func (b *fakeBatch) Write() error     { return b.db.write(b.Batch.Write) }
func (b *fakeBatch) WriteSync() error { return b.db.write(b.Batch.WriteSync) }

// fakeIterator has no more entries after an error and does not return it from
// Close, as GoLevelDB does.
type fakeIterator struct {
	dbm.Iterator
	db *fakeDB
}

func (it *fakeIterator) Valid() bool  { return it.db.err == nil && it.Iterator.Valid() }
func (it *fakeIterator) Error() error { return it.db.err }

func newFakeGoLevelDB(err error) (db *goLevelDB, exits *[]int, logs *bytes.Buffer) {
	exits, logs = new([]int), new(bytes.Buffer)
	db = newGoLevelDB(&fakeDB{dbm.NewMemDB(), err}, log.NewTMLogger(logs))
	db.exit = func(code int) { *exits = append(*exits, code) }
	return db, exits, logs
}

func goLevelDBWrites() map[string]func(dbm.DB) error {
	key, value := []byte("key"), []byte("value")
	batch := func(write func(dbm.Batch) error) func(dbm.DB) error {
		return func(db dbm.DB) error {
			b := db.NewBatch()
			defer b.Close()
			if err := b.Set(key, value); err != nil {
				return err
			}
			return write(b)
		}
	}
	return map[string]func(dbm.DB) error{
		"Set":             func(db dbm.DB) error { return db.Set(key, value) },
		"SetSync":         func(db dbm.DB) error { return db.SetSync(key, value) },
		"Delete":          func(db dbm.DB) error { return db.Delete(key) },
		"DeleteSync":      func(db dbm.DB) error { return db.DeleteSync(key) },
		"Batch.Write":     batch(dbm.Batch.Write),
		"Batch.WriteSync": batch(dbm.Batch.WriteSync),
	}
}

func TestGoLevelDBExitsWhenAWriteFails(t *testing.T) {
	for name, write := range goLevelDBWrites() {
		t.Run(name, func(t *testing.T) {
			db, exits, logs := newFakeGoLevelDB(errDisk)
			require.ErrorIs(t, write(db), errDisk)
			require.Equal(t, []int{1}, *exits)
			require.Contains(t, logs.String(), errDisk.Error())
		})
	}
}

// After Close, any error belongs to the shutdown, whatever it is.
func TestGoLevelDBShutdownIsNoFailure(t *testing.T) {
	for name, write := range goLevelDBWrites() {
		t.Run(name, func(t *testing.T) {
			db, exits, logs := newFakeGoLevelDB(nil)
			it, err := db.Iterator(nil, nil)
			require.NoError(t, err)
			require.NoError(t, db.Close())
			db.DB.(*fakeDB).err = errAfterClose

			require.ErrorIs(t, write(db), errAfterClose)
			require.Empty(t, *exits)
			require.Empty(t, logs.String())
			require.NoError(t, it.Close(), "an iterator that was open across Close")
		})
	}
}

func TestGoLevelDBIteratorReturnsReadErrorFromClose(t *testing.T) {
	for _, readErr := range []error{nil, errDisk} {
		db, exits, _ := newFakeGoLevelDB(readErr)
		for _, open := range []func(start, end []byte) (dbm.Iterator, error){db.Iterator, db.ReverseIterator} {
			it, err := open(nil, nil)
			require.NoError(t, err)
			require.False(t, it.Valid())
			require.Equal(t, readErr, it.Close())
			require.NoError(t, it.Close(), "second Close")
		}
		require.Empty(t, *exits, "a read error is for the caller to handle")
	}
}

// The daemon opens a real GoLevelDB this way. Ordinary use works as before.
func TestGoLevelDBOrdinaryUse(t *testing.T) {
	opened, err := OpenDBWithLogger("test", dbm.GoLevelDBBackend, t.TempDir(), log.NewNopLogger())
	require.NoError(t, err)
	db, ok := opened.(*goLevelDB)
	require.True(t, ok)
	db.exit = func(int) { t.Error("the process would have ended") }

	for name, write := range goLevelDBWrites() {
		require.NoError(t, write(db), name)
	}
	require.NoError(t, db.Set([]byte("a"), []byte{}))

	// Refused input is returned to the caller.
	require.Error(t, db.Set(nil, []byte("v")))
	require.Error(t, db.SetSync([]byte("k"), nil))
	require.Error(t, db.Delete(nil))
	require.Error(t, db.DeleteSync(nil))
	batch := db.NewBatch()
	require.NoError(t, batch.Set([]byte("b"), []byte("2")))
	require.NoError(t, batch.Write())
	require.Error(t, batch.Write())
	require.NoError(t, batch.Close())
	batch = db.NewBatch()
	require.NoError(t, batch.Close())
	require.Error(t, batch.WriteSync())

	it, err := db.Iterator([]byte("a"), []byte("c"))
	require.NoError(t, err)
	var keys []string
	for ; it.Valid(); it.Next() {
		keys = append(keys, string(it.Key()))
	}
	require.NoError(t, it.Error())
	require.NoError(t, it.Close())
	require.NoError(t, it.Close())
	require.Equal(t, []string{"a", "b"}, keys)

	require.NoError(t, db.Close())
	for name, write := range goLevelDBWrites() {
		require.Error(t, write(db), name)
	}
}
