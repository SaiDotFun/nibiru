package snapshot

import (
	"bytes"
	"compress/zlib"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	protoio "github.com/cosmos/gogoproto/io"
	"github.com/cosmos/gogoproto/proto"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	snapshottypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const testHeight = 7

var commitKey = flat.MetaKey("commit/latest")

// node is a flat store reduced to what snapshots touch, on a real database.
type node struct {
	db *pebble.DB
	// info is set by Commit or by the last restore.
	info  storetypes.CommitInfo
	close func() error
}

// These serve the tests in package snapshot_test, which import the app.
type TestNode = *node

var (
	OpenNode   = openNode
	NewManager = newManager
)

var _ snapshottypes.VerifiedSnapshotter = (*node)(nil)

func openNode(t testing.TB, dir string) *node {
	db, err := pebble.Open(dir, &pebble.Options{Logger: quiet{}})
	require.NoError(t, err)
	n := &node{db: db, close: sync.OnceValue(db.Close)}
	t.Cleanup(func() { _ = n.close() })
	return n
}

type quiet struct{}

func (quiet) Infof(string, ...any)           {}
func (quiet) Fatalf(format string, a ...any) { panic(fmt.Sprintf(format, a...)) }

// fill writes count records to each of two stores, plus an empty one.
func (n *node) fill(t testing.TB, count int) {
	n.Commit(t, testHeight, []string{"bank", "empty", "wasm"}, func(store string, set func(k, v []byte)) {
		if store == "empty" {
			return
		}
		for i := range count {
			// Zero bytes and an empty value exercise the encodings.
			key := fmt.Appendf(nil, "%s\x00%08d", store, i)
			seed := sha256.Sum256(key)
			set(key, bytes.Repeat(seed[:], i%5))
		}
	})
}

// Commit writes each store's records and computes the app hash apart from the
// code under test.
func (n *node) Commit(
	t testing.TB, height int64, stores []string,
	records func(store string, set func(k, v []byte)),
) {
	info := storetypes.CommitInfo{Version: height}
	batch := n.db.NewBatch()
	for _, store := range stores {
		var sum lthash.Summary
		records(store, func(key, value []byte) {
			require.NoError(t, batch.Set(flat.LiveKey(store, key), value, nil))
			sum.Add(store, key, value)
		})
		require.NoError(t, batch.Set(flat.SummaryKey(store), sum[:], nil))
		hash := sum.Checksum()
		info.StoreInfos = append(info.StoreInfos, storetypes.StoreInfo{
			Name: store, CommitId: storetypes.CommitID{Hash: hash[:]},
		})
	}
	require.NoError(t, batch.Commit(pebble.Sync))
	n.info = info
}

func (n *node) AppHash() []byte                   { return n.info.Hash() }
func (n *node) Height() int64                     { return n.info.Version }
func (n *node) LastCommitID() storetypes.CommitID { return n.info.CommitID() }

func (n *node) stores() (names []string) {
	for _, store := range n.info.StoreInfos {
		names = append(names, store.Name)
	}
	return names
}
func (n *node) Close() error { return nil }

func (n *node) Get(string, []byte) (flat.Value, error) { panic("not used") }

func (n *node) Iterator(store string, _, _ []byte, _ bool) (flat.Iterator, error) {
	prefix := flat.LiveKey(store, nil)
	end := bytes.Clone(prefix)
	end[len(end)-1]++
	it, err := n.db.NewIter(&pebble.IterOptions{LowerBound: prefix, UpperBound: end})
	if err != nil {
		return nil, err
	}
	it.First()
	return &iterator{Iterator: it, prefix: len(prefix)}, nil
}

type iterator struct {
	*pebble.Iterator
	prefix int
}

func (it *iterator) Next()         { it.Iterator.Next() }
func (it *iterator) Key() []byte   { return it.Iterator.Key()[it.prefix:] }
func (it *iterator) Value() []byte { return it.Iterator.Value() }

func (n *node) Snapshot(_ uint64, w protoio.Writer) error {
	return Export(w, n, n.stores(), n.AppHash())
}
func (n *node) PruneSnapshotHeight(int64)  {}
func (n *node) SetSnapshotInterval(uint64) {}
func (n *node) SnapshotFormat() uint32     { return Format }
func (n *node) FinishRestore() error       { return Finish(n.db) }

func (n *node) Restore(uint64, uint32, protoio.Reader) (snapshottypes.SnapshotItem, error) {
	return snapshottypes.SnapshotItem{}, errors.New("unverified restore")
}

func (n *node) RestoreVerified(
	height uint64, appHash []byte, dir string, r protoio.Reader,
) (snapshottypes.SnapshotItem, error) {
	return Restore(n.db, dir, int64(height), appHash, r, n.meta)
}

func (n *node) meta(info storetypes.CommitInfo) ([]Record, error) {
	n.info = info
	value, err := info.Marshal()
	return []Record{{Key: commitKey, Value: value}}, err
}

// dump returns every record in the database.
func (n *node) dump(t testing.TB) map[string]string {
	it, err := n.db.NewIter(nil)
	require.NoError(t, err)
	out := map[string]string{}
	for it.First(); it.Valid(); it.Next() {
		out[string(it.Key())] = string(it.Value())
	}
	require.NoError(t, it.Close())
	return out
}

func requireSameState(t *testing.T, want, got *node) {
	t.Helper()
	records := got.dump(t)
	require.Contains(t, records, string(commitKey))
	require.Equal(t, "\x00\x00\x00\x00\x00\x00\x00\x07", records[string(oldestKey)])
	delete(records, string(commitKey))
	delete(records, string(oldestKey))
	require.Equal(t, want.dump(t), records)
}

// smallTables makes a restore span several tables.
func smallTables(t *testing.T) {
	old := tableSize
	tableSize = 16 << 10
	t.Cleanup(func() { tableSize = old })
}

// itemReader feeds items without the chunk and compression layers.
type itemReader struct {
	items []*snapshottypes.SnapshotItem
	err   error
}

func (r *itemReader) ReadMsg(msg proto.Message) error {
	if len(r.items) == 0 {
		if r.err != nil {
			return r.err
		}
		return io.EOF
	}
	*msg.(*snapshottypes.SnapshotItem) = *r.items[0]
	r.items = r.items[1:]
	return nil
}

func storeItem(name string) *snapshottypes.SnapshotItem {
	return &snapshottypes.SnapshotItem{Item: &snapshottypes.SnapshotItem_Store{
		Store: &snapshottypes.SnapshotStoreItem{Name: name},
	}}
}

func kvItem(key, value string) *snapshottypes.SnapshotItem {
	return &snapshottypes.SnapshotItem{Item: &snapshottypes.SnapshotItem_KV{
		KV: &snapshottypes.SnapshotKVItem{Key: []byte(key), Value: []byte(value)},
	}}
}

func hashOf(stores map[string]map[string]string) []byte {
	info := storetypes.CommitInfo{}
	for name, records := range stores {
		var sum lthash.Summary
		for key, value := range records {
			sum.Add(name, []byte(key), []byte(value))
		}
		hash := sum.Checksum()
		info.StoreInfos = append(info.StoreInfos, storetypes.StoreInfo{
			Name: name, CommitId: storetypes.CommitID{Hash: hash[:]},
		})
	}
	return info.Hash()
}

func TestRestoreRejectsBadStreams(t *testing.T) {
	type items = []*snapshottypes.SnapshotItem
	good := hashOf(map[string]map[string]string{"bank": {"a": "1", "b": "2"}, "wasm": {}})
	readErr := errors.New("stream broke")
	for name, tc := range map[string]struct {
		items items
		err   error
		want  error
	}{
		"duplicate key":    {items: items{storeItem("bank"), kvItem("a", "1"), kvItem("a", "1"), kvItem("b", "2"), storeItem("wasm")}, want: flat.ErrCorrupt},
		"unordered keys":   {items: items{storeItem("bank"), kvItem("b", "2"), kvItem("a", "1"), storeItem("wasm")}, want: flat.ErrCorrupt},
		"duplicate store":  {items: items{storeItem("bank"), kvItem("a", "1"), storeItem("bank"), kvItem("b", "2"), storeItem("wasm")}, want: flat.ErrCorrupt},
		"unordered stores": {items: items{storeItem("wasm"), storeItem("bank"), kvItem("a", "1"), kvItem("b", "2")}, want: flat.ErrCorrupt},
		"unnamed store":    {items: items{storeItem("")}, want: flat.ErrCorrupt},
		"no store":         {items: items{kvItem("a", "1")}, want: flat.ErrCorrupt},
		"empty item":       {items: items{storeItem("bank"), {}}, want: flat.ErrCorrupt},
		"changed value":    {items: items{storeItem("bank"), kvItem("a", "1"), kvItem("b", "3"), storeItem("wasm")}, want: ErrAppHash},
		"missing record":   {items: items{storeItem("bank"), kvItem("a", "1"), storeItem("wasm")}, want: ErrAppHash},
		"missing store":    {items: items{storeItem("bank"), kvItem("a", "1"), kvItem("b", "2")}, want: ErrAppHash},
		"extra store":      {items: items{storeItem("a"), storeItem("bank"), kvItem("a", "1"), kvItem("b", "2"), storeItem("wasm")}, want: ErrAppHash},
		"no items":         {want: ErrAppHash},
		"read error":       {items: items{storeItem("bank"), kvItem("a", "1")}, err: readErr, want: readErr},
	} {
		t.Run(name, func(t *testing.T) {
			n := openNode(t, t.TempDir())
			dir := filepath.Join(t.TempDir(), "restore")
			_, err := Restore(n.db, dir, testHeight, good, &itemReader{items: tc.items, err: tc.err}, n.meta)
			require.ErrorIs(t, err, tc.want)
			require.ErrorIs(t, err, snapshottypes.ErrInvalidSnapshot)
			require.Empty(t, n.dump(t), "a rejected snapshot must leave no records")
			require.NoDirExists(t, dir)
			require.Zero(t, n.info.Version, "meta must run only after the hash check")
		})
	}

	// The same records in order restore, so the cases above fail for their own reason.
	n := openNode(t, t.TempDir())
	_, err := Restore(n.db, filepath.Join(t.TempDir(), "restore"), testHeight, good,
		&itemReader{items: items{storeItem("bank"), kvItem("a", "1"), kvItem("b", "2"), storeItem("wasm")}}, n.meta)
	require.NoError(t, err)
	require.Equal(t, good, n.info.Hash())
}

func TestRestoreNeedsTrustedHashAndEmptyDatabase(t *testing.T) {
	n := openNode(t, t.TempDir())
	dir := filepath.Join(t.TempDir(), "restore")
	_, err := Restore(n.db, dir, testHeight, nil, &itemReader{}, n.meta)
	require.ErrorContains(t, err, "trusted app hash")

	n.fill(t, 3)
	before := n.dump(t)
	_, err = Restore(n.db, dir, testHeight, n.AppHash(), &itemReader{}, n.meta)
	require.ErrorIs(t, err, ErrStateExists)
	require.Equal(t, before, n.dump(t))
}

func TestMetaRecordsAreChecked(t *testing.T) {
	hash := hashOf(map[string]map[string]string{"bank": {}})
	for name, records := range map[string][]Record{
		"live key":  {{Key: flat.LiveKey("bank", []byte("x"))}},
		"duplicate": {{Key: commitKey}, {Key: commitKey}},
		"marker":    {{Key: unfinishedKey}},
	} {
		n := openNode(t, t.TempDir())
		_, err := Restore(n.db, filepath.Join(t.TempDir(), "restore"), testHeight, hash,
			&itemReader{items: []*snapshottypes.SnapshotItem{storeItem("bank")}},
			func(storetypes.CommitInfo) ([]Record, error) { return records, nil })
		require.Error(t, err, name)
		require.Empty(t, n.dump(t), name)
	}
}

func TestExportRejectsStateThatMissesTheAppHash(t *testing.T) {
	n := openNode(t, t.TempDir())
	n.fill(t, 10)
	w := protoio.NewDelimitedWriter(io.Discard)
	require.NoError(t, Export(w, n, n.stores(), n.AppHash()))
	require.ErrorIs(t, Export(w, n, n.stores()[:2], n.AppHash()), ErrAppHash)
	require.ErrorContains(t, Export(w, n, []string{"wasm", "bank"}, n.AppHash()), "out of order")

	require.NoError(t, n.db.Set(flat.LiveKey("bank", []byte("stray")), nil, pebble.Sync))
	require.ErrorIs(t, Export(w, n, n.stores(), n.AppHash()), ErrAppHash)
}

// codeExtension stands for the Wasm extension: payloads kept outside the store.
type codeExtension struct {
	codes [][]byte
	fail  error
}

func (e *codeExtension) SnapshotName() string       { return "wasm" }
func (e *codeExtension) SnapshotFormat() uint32     { return 1 }
func (e *codeExtension) SupportedFormats() []uint32 { return []uint32{1} }

func (e *codeExtension) SnapshotExtension(_ uint64, write snapshottypes.ExtensionPayloadWriter) error {
	for _, code := range e.codes {
		if err := write(code); err != nil {
			return err
		}
	}
	return nil
}

func (e *codeExtension) RestoreExtension(_ uint64, _ uint32, read snapshottypes.ExtensionPayloadReader) error {
	if e.fail != nil {
		return e.fail
	}
	for {
		code, err := read()
		if err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		e.codes = append(e.codes, code)
	}
}

func newManager(t testing.TB, dir string, n *node, exts ...snapshottypes.ExtensionSnapshotter) *snapshots.Manager {
	store, err := snapshots.NewStore(dbm.NewMemDB(), dir)
	require.NoError(t, err)
	m := snapshots.NewManager(store, snapshottypes.NewSnapshotOptions(1, 2), n, nil, log.NewNopLogger())
	require.NoError(t, m.RegisterExtensions(exts...))
	return m
}

// takeSnapshot fills a source node and returns its snapshot and chunks. Test
// chunks are re-split, because real ones hold 10 MB.
func takeSnapshot(t testing.TB, count, chunkCount int, ext *codeExtension) (*node, snapshottypes.Snapshot, [][]byte) {
	source := openNode(t, t.TempDir())
	source.fill(t, count)
	m := newManager(t, t.TempDir(), source, ext)
	created, err := m.Create(testHeight)
	require.NoError(t, err)
	require.Equal(t, Format, created.Format)
	var all []byte
	for i := range created.Chunks {
		chunk, err := m.LoadChunk(testHeight, Format, i)
		require.NoError(t, err)
		all = append(all, chunk...)
	}
	var chunks [][]byte
	for i := range chunkCount {
		chunks = append(chunks, all[i*len(all)/chunkCount:(i+1)*len(all)/chunkCount])
	}
	return source, describe(chunks), chunks
}

func describe(chunks [][]byte) snapshottypes.Snapshot {
	s := snapshottypes.Snapshot{Height: testHeight, Format: Format, Chunks: uint32(len(chunks))}
	for _, chunk := range chunks {
		hash := sha256.Sum256(chunk)
		s.Metadata.ChunkHashes = append(s.Metadata.ChunkHashes, hash[:])
	}
	return s
}

// TestDroppedRestoreGivesWayToTheNextOffer covers a syncer that gives up on a
// snapshot between chunks, as it does when a chunk times out.
func TestDroppedRestoreGivesWayToTheNextOffer(t *testing.T) {
	source, snap, chunks := takeSnapshot(t, 2000, 6, &codeExtension{codes: [][]byte{{1}}})
	for _, applied := range []int{0, 3, 5} {
		target := openNode(t, t.TempDir())
		m := newManager(t, t.TempDir(), target, &codeExtension{})
		require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
		_, err := apply(m, chunks[:applied])
		require.NoError(t, err)

		require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
		done, err := apply(m, chunks)
		require.NoError(t, err)
		require.True(t, done)
		requireSameState(t, source, target)
	}
}

func apply(m *snapshots.Manager, chunks [][]byte) (done bool, err error) {
	for _, chunk := range chunks {
		if done, err = m.RestoreChunk(chunk); err != nil {
			return done, err
		}
	}
	return done, nil
}

func TestManagerRoundTrip(t *testing.T) {
	smallTables(t)
	source, snap, chunks := takeSnapshot(t, 5000, 6, &codeExtension{codes: [][]byte{{1, 2}, {3}}})

	target := openNode(t, t.TempDir())
	ext := &codeExtension{}
	m := newManager(t, t.TempDir(), target, ext)
	require.Error(t, m.Restore(snap), "a restore without the app hash must fail")
	require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
	done, err := apply(m, chunks)
	require.NoError(t, err)
	require.True(t, done)

	requireSameState(t, source, target)
	require.Equal(t, [][]byte{{1, 2}, {3}}, ext.codes)
	require.Equal(t, source.AppHash(), target.info.Hash())
	require.EqualValues(t, testHeight, target.info.Version)

	// The restored node serves the same snapshot, byte for byte.
	list, err := m.List()
	require.NoError(t, err)
	require.Len(t, list, 1)
	again, err := newManager(t, t.TempDir(), target, ext).Create(testHeight)
	require.NoError(t, err)
	joined := sha256.Sum256(bytes.Join(chunks, nil))
	require.Equal(t, joined[:], again.Hash)
}

func TestManagerRejectsBadChunks(t *testing.T) {
	source, snap, chunks := takeSnapshot(t, 2000, 6, &codeExtension{codes: [][]byte{{1}}})
	flipped := bytes.Clone(chunks[3])
	flipped[len(flipped)/2] ^= 1

	target := openNode(t, t.TempDir())
	m := newManager(t, t.TempDir(), target, &codeExtension{})

	// A chunk that misses its advertised hash can be fetched again.
	require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
	_, err := apply(m, chunks[:3])
	require.NoError(t, err)
	for name, chunk := range map[string][]byte{
		"damaged": flipped, "missing": chunks[4], "truncated": chunks[3][:10],
	} {
		_, err = m.RestoreChunk(chunk)
		require.ErrorIs(t, err, snapshottypes.ErrChunkHashMismatch, name)
	}
	done, err := apply(m, chunks[3:])
	require.NoError(t, err)
	require.True(t, done)
	requireSameState(t, source, target)

	// A peer can also advertise hashes that match its bad chunks.
	for name, bad := range map[string][][]byte{
		"damaged":        {chunks[0], chunks[1], chunks[2], flipped, chunks[4], chunks[5]},
		"missing first":  chunks[1:],
		"missing middle": {chunks[0], chunks[1], chunks[3], chunks[4], chunks[5]},
		"missing last":   chunks[:5],
		"reordered":      {chunks[0], chunks[2], chunks[1], chunks[3], chunks[4], chunks[5]},
		"repeated":       {chunks[0], chunks[1], chunks[1], chunks[2], chunks[3], chunks[4], chunks[5]},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			target := openNode(t, t.TempDir())
			m := newManager(t, t.TempDir(), target, &codeExtension{})
			require.NoError(t, m.RestoreWithAppHash(describe(bad), source.AppHash()))
			done, err := apply(m, bad)
			require.ErrorIs(t, err, snapshottypes.ErrInvalidSnapshot)
			require.False(t, done)
			require.Empty(t, target.dump(t))
			list, err := m.List()
			require.NoError(t, err)
			require.Empty(t, list, "a bad snapshot must not be offered to peers")

			// The node accepts the next offer.
			require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
			done, err = apply(m, chunks)
			require.NoError(t, err)
			require.True(t, done)
			requireSameState(t, source, target)
		})
	}

	t.Run("another chain's state", func(t *testing.T) {
		target := openNode(t, t.TempDir())
		m := newManager(t, t.TempDir(), target, &codeExtension{})
		require.NoError(t, m.RestoreWithAppHash(snap, bytes.Repeat([]byte{7}, 32)))
		_, err := apply(m, chunks)
		require.ErrorIs(t, err, ErrAppHash)
		require.Empty(t, target.dump(t))
	})
}

func TestBadFirstChunkIsReportedBeforeTheLast(t *testing.T) {
	source, _, chunks := takeSnapshot(t, 2000, 6, &codeExtension{})
	bad := append([][]byte{[]byte("not a zlib stream")}, chunks...)
	m := newManager(t, t.TempDir(), openNode(t, t.TempDir()), &codeExtension{})
	require.NoError(t, m.RestoreWithAppHash(describe(bad), source.AppHash()))
	_, err := m.RestoreChunk(bad[0])
	require.NoError(t, err)
	time.Sleep(200 * time.Millisecond) // the restore runs in its own goroutine
	_, err = m.RestoreChunk(bad[1])
	require.ErrorIs(t, err, snapshottypes.ErrInvalidSnapshot)
}

func TestFailedExtensionLeavesUnfinishedState(t *testing.T) {
	source, snap, chunks := takeSnapshot(t, 100, 2, &codeExtension{codes: [][]byte{{1}}})
	path := t.TempDir()
	target := openNode(t, path)
	ext := &codeExtension{fail: errors.New("bad code")}
	m := newManager(t, t.TempDir(), target, ext)
	require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
	_, err := apply(m, chunks)
	require.ErrorContains(t, err, "bad code")

	// The next restore replaces the unfinished state without a restart.
	ext.fail = nil
	require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
	_, err = apply(m, chunks)
	require.NoError(t, err)
	requireSameState(t, source, target)

	// Finished state survives reopening and is not replaced.
	require.NoError(t, target.close())
	target = openNode(t, path)
	discarded, err := DiscardUnfinished(target.db)
	require.NoError(t, err)
	require.False(t, discarded)
	requireSameState(t, source, target)
}

// The records match the app hash, but the extension part of the stream is bad.
func TestBadExtensionGivesWayToTheNextOffer(t *testing.T) {
	source := openNode(t, t.TempDir())
	source.fill(t, 100)
	m := newManager(t, t.TempDir(), source)
	_, err := m.Create(testHeight)
	require.NoError(t, err)
	chunk, err := m.LoadChunk(testHeight, Format, 0)
	require.NoError(t, err)
	zr, err := zlib.NewReader(bytes.NewReader(chunk))
	require.NoError(t, err)
	records, err := io.ReadAll(zr)
	require.NoError(t, err)

	extension := func(name string, format uint32) *snapshottypes.SnapshotItem {
		return &snapshottypes.SnapshotItem{Item: &snapshottypes.SnapshotItem_Extension{
			Extension: &snapshottypes.SnapshotExtensionMeta{Name: name, Format: format},
		}}
	}
	// tail is written after the items as it is.
	stream := func(tail string, items ...*snapshottypes.SnapshotItem) [][]byte {
		var out bytes.Buffer
		zw := zlib.NewWriter(&out)
		_, err := zw.Write(records)
		require.NoError(t, err)
		w := protoio.NewDelimitedWriter(zw)
		for _, item := range items {
			require.NoError(t, w.WriteMsg(item))
		}
		_, err = io.WriteString(zw, tail)
		require.NoError(t, err)
		require.NoError(t, zw.Close())
		return [][]byte{out.Bytes()}
	}
	wasm := extension("wasm", 1)
	good := stream("", wasm)
	for name, bad := range map[string][][]byte{
		"damaged payload":     stream("\x01\xff", wasm),
		"duplicate extension": stream("", wasm, wasm),
		"unknown extension":   stream("", wasm, extension("other", 1)),
		"unknown format":      stream("", extension("wasm", 2)),
		"unknown item":        stream("", wasm, storeItem("late")),
	} {
		t.Run(name, func(t *testing.T) {
			target := openNode(t, t.TempDir())
			m := newManager(t, t.TempDir(), target, &codeExtension{})
			require.NoError(t, m.RestoreWithAppHash(describe(bad), source.AppHash()))
			_, err := apply(m, bad)
			require.ErrorIs(t, err, snapshottypes.ErrInvalidSnapshot)

			require.NoError(t, m.RestoreWithAppHash(describe(good), source.AppHash()))
			done, err := apply(m, good)
			require.NoError(t, err)
			require.True(t, done)
			requireSameState(t, source, target)
		})
	}
}

func TestSnapshotWithoutTheExtensionIsRejected(t *testing.T) {
	source := openNode(t, t.TempDir())
	source.fill(t, 100)
	m := newManager(t, t.TempDir(), source)
	snap, err := m.Create(testHeight)
	require.NoError(t, err)
	chunk, err := m.LoadChunk(testHeight, Format, 0)
	require.NoError(t, err)

	target := openNode(t, t.TempDir())
	m = newManager(t, t.TempDir(), target, &codeExtension{})
	require.NoError(t, m.RestoreWithAppHash(*snap, source.AppHash()))
	_, err = m.RestoreChunk(chunk)
	require.ErrorIs(t, err, snapshottypes.ErrInvalidSnapshot)
	discarded, err := DiscardUnfinished(target.db)
	require.NoError(t, err)
	require.True(t, discarded)
	require.Empty(t, target.dump(t))
}

func TestLocalRestoreNeedsAnAppHash(t *testing.T) {
	n := openNode(t, t.TempDir())
	n.fill(t, 10)
	m := newManager(t, t.TempDir(), n)
	_, err := m.Create(testHeight)
	require.NoError(t, err)
	before := n.dump(t)
	require.ErrorContains(t, m.RestoreLocalSnapshot(testHeight, Format), "trusted app hash")
	require.Equal(t, before, n.dump(t))
}

const killEnv = "FLAT_SNAPSHOT_KILL_DIR"

// TestKilledRestore kills a process with SIGKILL while it stages records, and
// another after it installed state but before Finish.
func TestKilledRestore(t *testing.T) {
	if dir := os.Getenv(killEnv); dir != "" {
		restoreUntilKilled(t, dir, os.Getenv(killEnv+"_AT"))
		return
	}
	for _, at := range []string{"staging", "installed"} {
		t.Run(at, func(t *testing.T) {
			dir := t.TempDir()
			cmd := exec.Command(os.Args[0], "-test.run=^TestKilledRestore$")
			cmd.Env = append(os.Environ(), killEnv+"="+dir, killEnv+"_AT="+at)
			out, err := cmd.StdoutPipe()
			require.NoError(t, err)
			require.NoError(t, cmd.Start())
			ready := make([]byte, len("ready"))
			_, err = io.ReadFull(out, ready)
			require.NoError(t, err)
			require.Equal(t, "ready", string(ready))
			require.NoError(t, cmd.Process.Kill())
			_ = cmd.Wait()

			staging := filepath.Join(dir, "snapshots", "restore")
			if at == "staging" {
				require.DirExists(t, staging, "the process must die mid-restore")
			}
			target := openNode(t, filepath.Join(dir, "db"))
			require.Equal(t, at == "installed", len(target.dump(t)) > 0)
			discarded, err := DiscardUnfinished(target.db)
			require.NoError(t, err)
			require.Equal(t, at == "installed", discarded)
			require.Empty(t, target.dump(t))

			source, snap, chunks := takeSnapshot(t, 3000, 4, &codeExtension{codes: [][]byte{{1}}})
			m := newManager(t, filepath.Join(dir, "snapshots"), target, &codeExtension{})
			require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
			done, err := apply(m, chunks)
			require.NoError(t, err)
			require.True(t, done)
			requireSameState(t, source, target)
			require.NoDirExists(t, staging)
		})
	}
}

// blockingExtension stops the restore after state is installed.
type blockingExtension struct{ codeExtension }

func (e *blockingExtension) RestoreExtension(uint64, uint32, snapshottypes.ExtensionPayloadReader) error {
	fmt.Print("ready")
	select {}
}

func restoreUntilKilled(t *testing.T, dir, at string) {
	smallTables(t)
	source, snap, chunks := takeSnapshot(t, 3000, 4, &codeExtension{codes: [][]byte{{1}}})
	target := openNode(t, filepath.Join(dir, "db"))
	m := newManager(t, filepath.Join(dir, "snapshots"), target, &blockingExtension{})
	require.NoError(t, m.RestoreWithAppHash(snap, source.AppHash()))
	if at == "installed" {
		_, err := apply(m, chunks)
		require.NoError(t, err)
	}
	_, err := apply(m, chunks[:3])
	require.NoError(t, err)
	for {
		if staged, _ := filepath.Glob(filepath.Join(dir, "snapshots", "restore", "*.sst")); len(staged) > 1 {
			break
		}
		time.Sleep(time.Millisecond)
	}
	fmt.Print("ready")
	select {}
}

// BenchmarkSnapshot measures creating and restoring 400,000 records.
func BenchmarkSnapshot(b *testing.B) {
	const count = 200_000 // in each of two stores
	source := openNode(b, b.TempDir())
	source.fill(b, count)
	m := newManager(b, b.TempDir(), source)
	snap, err := m.Create(testHeight)
	require.NoError(b, err)
	perRecord := func(b *testing.B) {
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*2*count), "ns/record")
	}
	b.Run("create", func(b *testing.B) {
		for b.Loop() {
			_, err := newManager(b, b.TempDir(), source).Create(testHeight)
			require.NoError(b, err)
		}
		perRecord(b)
	})
	b.Run("restore", func(b *testing.B) {
		for b.Loop() {
			target := newManager(b, b.TempDir(), openNode(b, b.TempDir()))
			require.NoError(b, target.RestoreWithAppHash(*snap, source.AppHash()))
			for i := range snap.Chunks {
				chunk, err := m.LoadChunk(testHeight, Format, i)
				require.NoError(b, err)
				_, err = target.RestoreChunk(chunk)
				require.NoError(b, err)
			}
		}
		perRecord(b)
	})
}
