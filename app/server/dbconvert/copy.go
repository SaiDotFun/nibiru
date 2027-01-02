package dbconvert

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	"github.com/syndtr/goleveldb/leveldb"
	"github.com/syndtr/goleveldb/leveldb/opt"
	"github.com/syndtr/goleveldb/leveldb/util"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
)

const progressEvery = 30 * time.Second

// tableSize is the raw size of each table handed to Pebble. A kill loses at
// most one table of progress.
var tableSize uint64 = 64 << 20

// openSource opens a GoLevelDB directory without changing it. The shared lock
// it holds keeps nodes that use GoLevelDB out until it is closed.
func openSource(dir string) (*leveldb.DB, error) {
	db, err := leveldb.OpenFile(dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	if err != nil {
		return nil, fmt.Errorf("open %s (is another process using it?): %w", dir, err)
	}
	return db, nil
}

// copyRecords writes every source record to a Pebble database at dst in key
// order. A database already at dst must be a prefix of the same source; the
// copy continues after its last key.
func copyRecords(src *leveldb.DB, dst string, logger log.Logger) (err error) {
	opts := (&pebble.Options{Logger: pebbleLogger{logger}}).EnsureDefaults()
	db, err := pebble.Open(dst, opts)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, db.Close()) }()

	last, resuming, err := lastKey(db)
	if err != nil {
		return err
	}
	it := src.NewIterator(&util.Range{Start: last}, &opt.ReadOptions{DontFillCache: true})
	defer it.Release()
	more := it.Next()
	if resuming {
		if !more || !bytes.Equal(it.Key(), last) {
			return fmt.Errorf("resume point %X is missing from the source: %w", last, errors.Join(errMismatch, it.Error()))
		}
		logger.Info("resuming database conversion", "after_key", hex.EncodeToString(last))
		more = it.Next()
	}

	var records, written uint64
	reported := time.Now()
	table := filepath.Join(dst, "convert.tmp")
	for more {
		file, err := vfs.Default.Create(table)
		if err != nil {
			return err
		}
		w := sstable.NewWriter(objstorageprovider.NewFileWritable(file),
			opts.MakeWriterOptions(6, db.FormatMajorVersion().MaxTableFormat()))
		for size := uint64(0); more && size < tableSize; more = it.Next() {
			if err := w.Set(it.Key(), it.Value()); err != nil {
				return errors.Join(err, w.Close())
			}
			size += uint64(len(it.Key()) + len(it.Value()))
			written += uint64(len(it.Key()) + len(it.Value()))
			records++
		}
		if err := errors.Join(it.Error(), w.Close()); err != nil {
			return err
		}
		// Ingest syncs the table and adds it atomically, so a kill leaves a
		// clean prefix of the source.
		if err := db.Ingest([]string{table}); err != nil {
			return err
		}
		checkpoint("ingest")
		if time.Since(reported) > progressEvery {
			reported = time.Now()
			logger.Info("converting database", "records", records, "raw_mib", written>>20)
		}
	}
	return it.Error()
}

func lastKey(db *pebble.DB) (key []byte, found bool, err error) {
	it, err := db.NewIter(nil)
	if err != nil {
		return nil, false, err
	}
	if it.Last() {
		key, found = append([]byte{}, it.Key()...), true
	}
	return key, found, errors.Join(it.Error(), it.Close())
}

var errMismatch = errors.New("converted database differs from its source")

// verifyRecords reopens the copy and compares it with the source record by
// record. The digest covers every length-prefixed key and value.
func verifyRecords(src *leveldb.DB, dst string, logger log.Logger) (records uint64, digest string, err error) {
	db, err := pebble.Open(dst, &pebble.Options{ReadOnly: true, Logger: pebbleLogger{logger}})
	if err != nil {
		return 0, "", err
	}
	defer func() { err = errors.Join(err, db.Close()) }()
	got, err := db.NewIter(nil)
	if err != nil {
		return 0, "", err
	}
	defer func() { err = errors.Join(err, got.Close()) }()
	want := src.NewIterator(nil, &opt.ReadOptions{DontFillCache: true})
	defer want.Release()

	hash := sha256.New()
	var size [8]byte
	reported := time.Now()
	moreWant, moreGot := want.Next(), got.First()
	for ; moreWant && moreGot; moreWant, moreGot = want.Next(), got.Next() {
		if !bytes.Equal(want.Key(), got.Key()) || !bytes.Equal(want.Value(), got.Value()) {
			return records, "", fmt.Errorf("%w at record %d, source key %X", errMismatch, records, want.Key())
		}
		for _, field := range [][]byte{got.Key(), got.Value()} {
			binary.BigEndian.PutUint64(size[:], uint64(len(field)))
			hash.Write(size[:])
			hash.Write(field)
		}
		records++
		if records%4096 == 0 && time.Since(reported) > progressEvery {
			reported = time.Now()
			logger.Info("verifying converted database", "records", records)
		}
	}
	if err := errors.Join(want.Error(), got.Error()); err != nil {
		return records, "", err
	}
	if moreWant != moreGot {
		return records, "", fmt.Errorf("%w: only one has more than %d records", errMismatch, records)
	}
	return records, hex.EncodeToString(hash.Sum(nil)), nil
}

type pebbleLogger struct{ log.Logger }

func (l pebbleLogger) Infof(format string, args ...any) { l.Debug(fmt.Sprintf(format, args...)) }

func (l pebbleLogger) Fatalf(format string, args ...any) {
	l.Error(fmt.Sprintf(format, args...))
	os.Exit(1)
}
