// Package snapshot streams the live records of a flat store and restores them.
//
// The stream lists stores in ascending name order. Each store starts with a
// Store item, which is written even when the store is empty because its name
// is part of the app hash, and continues with KV items in ascending key order.
// Extension items follow the last store and belong to the snapshot manager.
//
// Restore never trusts the stream. It recomputes each store's summary from the
// records, and the database changes only after the resulting app hash equals
// the hash the caller already trusts.
package snapshot

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/objstorage/objstorageprovider"
	"github.com/cockroachdb/pebble/sstable"
	"github.com/cockroachdb/pebble/vfs"
	protoio "github.com/cosmos/gogoproto/io"

	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Format identifies the flat record stream. Nodes must produce identical bytes
// for a height, so any change to the stream needs a new number.
const Format uint32 = 4

// tableSize is the approximate size of each staged table. Tests lower it.
var tableSize uint64 = 64 << 20

// unfinishedKey is installed together with restored state and removed by
// Finish, so state whose extensions were never restored is recognizable.
var unfinishedKey = flat.MetaKey("restore/unfinished")

// oldestKey holds the oldest height with history as a big-endian uint64. A
// restored database has none before the snapshot. The backfill lowers it later.
var oldestKey = flat.MetaKey("backfill/oldest")

var (
	// ErrAppHash means the records do not produce the trusted app hash.
	ErrAppHash = errors.New("app hash mismatch")
	// ErrStateExists means the database already holds finished flat state.
	ErrStateExists = errors.New("flat snapshot: database already holds state")
)

// Record is one physical database record.
type Record struct {
	Key   []byte
	Value []byte
}

// MetaFunc returns the NSMeta records that make restored state loadable, which
// are the commit info and latest height. Restore adds the history coverage. All
// of them are installed with the live records.
type MetaFunc func(info storetypes.CommitInfo) ([]Record, error)

// commitInfo combines store summaries as a commit at height does.
type commitInfo struct {
	height int64
	stores []storetypes.StoreInfo
}

func (c *commitInfo) add(name string, sum lthash.Summary) {
	hash := sum.Checksum()
	c.stores = append(c.stores, storetypes.StoreInfo{
		Name:     name,
		CommitId: storetypes.CommitID{Version: c.height, Hash: hash[:]},
	})
}

func (c *commitInfo) verify(appHash []byte) (storetypes.CommitInfo, error) {
	info := storetypes.CommitInfo{Version: c.height, StoreInfos: c.stores}
	if got := info.Hash(); len(got) == 0 || !bytes.Equal(got, appHash) {
		return info, fmt.Errorf("%w at height %d: records give %X, want %X",
			ErrAppHash, c.height, got, appHash)
	}
	return info, nil
}

// Export writes every record of the named stores at the reader's height.
// stores must be all persistent stores in ascending order. It fails, and the
// snapshot must be discarded, if the records do not produce appHash.
func Export(
	w protoio.Writer, r flat.Reader, stores []string, appHash []byte,
) error {
	commit := commitInfo{height: r.Height()}
	for i, name := range stores {
		if name == "" || i > 0 && name <= stores[i-1] {
			return fmt.Errorf("flat snapshot: store %q is out of order", name)
		}
		if err := exportStore(w, r, name, &commit); err != nil {
			return fmt.Errorf("flat snapshot: export store %q: %w", name, err)
		}
	}
	_, err := commit.verify(appHash)
	return err
}

func exportStore(
	w protoio.Writer, r flat.Reader, name string, commit *commitInfo,
) (err error) {
	err = w.WriteMsg(&snapshottypes.SnapshotItem{
		Item: &snapshottypes.SnapshotItem_Store{
			Store: &snapshottypes.SnapshotStoreItem{Name: name},
		},
	})
	if err != nil {
		return err
	}
	it, err := r.Iterator(name, nil, nil, false)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()

	records := lthash.NewBuilder(name)
	kv := &snapshottypes.SnapshotKVItem{}
	item := &snapshottypes.SnapshotItem{Item: &snapshottypes.SnapshotItem_KV{KV: kv}}
	for ; it.Valid(); it.Next() {
		kv.Key, kv.Value = it.Key(), it.Value()
		if err := records.Add(kv.Key, kv.Value); err != nil {
			return err
		}
		if err := w.WriteMsg(item); err != nil {
			return err
		}
	}
	if err := it.Error(); err != nil {
		return err
	}
	commit.add(name, records.Summary())
	return nil
}

// Restore reads a snapshot of height and installs it in db.
//
// Records are staged as sorted tables in dir, which Restore owns: it empties
// dir first and removes it on return. After the app hash matches, one atomic
// ingest installs the live records, the recomputed summaries and the records
// from meta. If Restore fails or the process dies before that, db holds no
// flat state.
//
// The returned item is the first one after the records, or an empty item at the
// end of the stream. Call Finish once the extensions that follow are restored.
func Restore(
	db *pebble.DB, dir string, height int64, appHash []byte,
	r protoio.Reader, meta MetaFunc,
) (next snapshottypes.SnapshotItem, err error) {
	if height <= 0 || len(appHash) == 0 {
		return next, errors.New(
			"flat snapshot: restore needs a positive height and a trusted app hash")
	}
	if _, err := DiscardUnfinished(db); err != nil {
		return next, err
	}
	if exists, err := hasState(db); err != nil {
		return next, err
	} else if exists {
		return next, ErrStateExists
	}

	if err := os.RemoveAll(dir); err != nil {
		return next, err
	}
	if err := os.MkdirAll(dir, 0o750); err != nil {
		return next, err
	}
	tables := &tableWriter{dir: dir, format: db.FormatMajorVersion().MaxTableFormat()}
	defer func() { err = errors.Join(err, tables.abort(), os.RemoveAll(dir)) }()

	commit := commitInfo{height: height}
	summaries, next, err := stageRecords(tables, &commit, r)
	if err != nil {
		return next, err
	}
	info, err := commit.verify(appHash)
	if err != nil {
		return next, invalid(err)
	}

	// Namespaces ascend from live records to summaries to meta, so the tables
	// stay sorted.
	for i, store := range info.StoreInfos {
		if err := tables.set(flat.SummaryKey(store.Name), summaries[i][:]); err != nil {
			return next, err
		}
	}
	records, err := meta(info)
	if err != nil {
		return next, err
	}
	if err := tables.setMeta(height, records); err != nil {
		return next, err
	}
	if err := tables.finishTable(); err != nil {
		return next, err
	}
	return next, db.Ingest(tables.paths)
}

// stageRecords copies the record part of the stream into tables. The builder
// rejects repeated and unordered keys.
func stageRecords(
	tables *tableWriter, commit *commitInfo, r protoio.Reader,
) (summaries []lthash.Summary, next snapshottypes.SnapshotItem, err error) {
	var (
		store   string
		records *lthash.Builder
	)
	endStore := func() {
		if records != nil {
			commit.add(store, records.Summary())
			summaries = append(summaries, records.Summary())
		}
	}
	for {
		next = snapshottypes.SnapshotItem{}
		if err := r.ReadMsg(&next); err == io.EOF {
			endStore()
			return summaries, snapshottypes.SnapshotItem{}, nil
		} else if err != nil {
			return nil, next, invalid(fmt.Errorf("read item: %w", err))
		}
		switch item := next.Item.(type) {
		case *snapshottypes.SnapshotItem_Store:
			// store starts as "", so this also rejects an empty name.
			name := item.Store.Name
			if name <= store {
				return nil, next, invalid(fmt.Errorf("%w: store %q after %q",
					flat.ErrCorrupt, name, store))
			}
			endStore()
			store, records = name, lthash.NewBuilder(name)

		case *snapshottypes.SnapshotItem_KV:
			if records == nil {
				return nil, next, invalid(fmt.Errorf("%w: record before any store", flat.ErrCorrupt))
			}
			key, value := item.KV.Key, item.KV.Value
			if err := records.Add(key, value); err != nil {
				return nil, next, invalid(err)
			}
			if err := tables.set(flat.LiveKey(store, key), value); err != nil {
				return nil, next, err
			}

		case *snapshottypes.SnapshotItem_Extension:
			endStore()
			return summaries, next, nil

		default:
			return nil, next, invalid(fmt.Errorf("%w: unexpected item %T", flat.ErrCorrupt, item))
		}
	}
}

// invalid marks an error as the snapshot's fault rather than the node's.
func invalid(err error) error {
	return fmt.Errorf("%w: %w", snapshottypes.ErrInvalidSnapshot, err)
}

// Finish marks restored state as complete.
func Finish(db *pebble.DB) error {
	return db.Delete(unfinishedKey, pebble.Sync)
}

// Unfinished reports whether a restore installed state but Finish never ran.
func Unfinished(db *pebble.DB) (bool, error) {
	_, closer, err := db.Get(unfinishedKey)
	if errors.Is(err, pebble.ErrNotFound) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	return true, closer.Close()
}

// DiscardUnfinished removes every flat record if a restore installed state but
// Finish never ran, and reports whether it did. Call it before loading a flat
// store, so an interrupted restore starts over from an empty one.
func DiscardUnfinished(db *pebble.DB) (bool, error) {
	if unfinished, err := Unfinished(db); err != nil || !unfinished {
		return false, err
	}
	start, end := []byte{flat.NSLive}, []byte{flat.NSMeta + 1}
	return true, db.DeleteRange(start, end, pebble.Sync)
}

func hasState(db *pebble.DB) (exists bool, err error) {
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSLive},
		UpperBound: []byte{flat.NSMeta},
	})
	if err != nil {
		return false, err
	}
	exists = it.First()
	return exists, errors.Join(it.Error(), it.Close())
}

// tableWriter writes ascending records to a sequence of table files.
type tableWriter struct {
	dir    string
	format sstable.TableFormat
	paths  []string
	open   *sstable.Writer
}

func (t *tableWriter) set(key, value []byte) error {
	if t.open == nil {
		path := filepath.Join(t.dir, fmt.Sprintf("%06d.sst", len(t.paths)))
		file, err := vfs.Default.Create(path)
		if err != nil {
			return err
		}
		t.paths = append(t.paths, path)
		t.open = sstable.NewWriter(objstorageprovider.NewFileWritable(file),
			sstable.WriterOptions{TableFormat: t.format})
	}
	if err := t.open.Set(key, value); err != nil {
		return err
	}
	if t.open.EstimatedSize() >= tableSize {
		return t.finishTable()
	}
	return nil
}

func (t *tableWriter) setMeta(height int64, records []Record) error {
	records = append([]Record{
		{Key: unfinishedKey},
		{Key: oldestKey, Value: binary.BigEndian.AppendUint64(nil, uint64(height))},
	}, records...)
	slices.SortFunc(records, func(a, b Record) int { return bytes.Compare(a.Key, b.Key) })
	for i, rec := range records {
		if len(rec.Key) < 2 || rec.Key[0] != flat.NSMeta {
			return fmt.Errorf("flat snapshot: %X is not a meta key", rec.Key)
		}
		if i > 0 && bytes.Equal(rec.Key, records[i-1].Key) {
			return fmt.Errorf("flat snapshot: duplicate meta key %X", rec.Key)
		}
		if err := t.set(rec.Key, rec.Value); err != nil {
			return err
		}
	}
	return nil
}

func (t *tableWriter) finishTable() error {
	if t.open == nil {
		return nil
	}
	w := t.open
	t.open = nil
	return w.Close()
}

// abort closes a table left open by an error. Its content is discarded.
func (t *tableWriter) abort() error { return t.finishTable() }
