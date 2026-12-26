package main

import (
	"sync/atomic"

	dbm "github.com/cometbft/cometbft-db"
)

// Reads counts what searches read from an index.
type Reads struct{ scanned, loaded, bytes atomic.Int64 }

// ReadCounts is a point in time view of Reads.
type ReadCounts struct {
	Scanned int64 `json:"scanned_keys"` // records an iterator stopped at
	Loaded  int64 `json:"loaded_keys"`  // records fetched by key
	Bytes   int64 `json:"loaded_bytes"` // size of the values fetched by key
}

func (r *Reads) Snapshot() ReadCounts {
	return ReadCounts{r.scanned.Load(), r.loaded.Load(), r.bytes.Load()}
}

type countingDB struct {
	dbm.DB
	reads *Reads
}

func (d countingDB) Get(key []byte) ([]byte, error) {
	value, err := d.DB.Get(key)
	d.reads.loaded.Add(1)
	d.reads.bytes.Add(int64(len(value)))
	return value, err
}

func (d countingDB) Iterator(start, end []byte) (dbm.Iterator, error) {
	return d.count(d.DB.Iterator(start, end))
}

func (d countingDB) ReverseIterator(start, end []byte) (dbm.Iterator, error) {
	return d.count(d.DB.ReverseIterator(start, end))
}

func (d countingDB) count(it dbm.Iterator, err error) (dbm.Iterator, error) {
	if err != nil {
		return nil, err
	}
	if it.Valid() {
		d.reads.scanned.Add(1)
	}
	return countingIterator{it, d.reads}, nil
}

type countingIterator struct {
	dbm.Iterator
	reads *Reads
}

func (it countingIterator) Next() {
	it.Iterator.Next()
	if it.Iterator.Valid() {
		it.reads.scanned.Add(1)
	}
}

// unsyncedDB skips the disk flush after each write. Generated data can be
// rebuilt, so durability would only slow loading down.
type unsyncedDB struct{ dbm.DB }

func (d unsyncedDB) SetSync(key, value []byte) error { return d.DB.Set(key, value) }
func (d unsyncedDB) DeleteSync(key []byte) error     { return d.DB.Delete(key) }
func (d unsyncedDB) NewBatch() dbm.Batch             { return unsyncedBatch{d.DB.NewBatch()} }

type unsyncedBatch struct{ dbm.Batch }

func (b unsyncedBatch) WriteSync() error { return b.Batch.Write() }
