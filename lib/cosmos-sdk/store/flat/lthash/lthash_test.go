package lthash

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"maps"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

var update = flag.Bool("update", false, "rewrite testdata/vectors.json")

const vectorsPath = "testdata/vectors.json"

type hexBytes []byte

func (h hexBytes) MarshalText() ([]byte, error) { return []byte(hex.EncodeToString(h)), nil }

func (h *hexBytes) UnmarshalText(b []byte) (err error) {
	*h, err = hex.DecodeString(string(b))
	return err
}

// vectors is the file other implementations check against. Keys, values and
// digests are hex. A null old or new value means the record is absent.
type vectors struct {
	Comment       string         `json:"comment"`
	RecordPrefix  string         `json:"record_prefix"`
	EmptyChecksum hexBytes       `json:"empty_checksum"`
	Records       []recordVector `json:"records"`
	Cases         []caseVector   `json:"cases"`
}

type recordVector struct {
	Name     string   `json:"name"`
	Store    string   `json:"store"`
	Key      hexBytes `json:"key"`
	Value    hexBytes `json:"value"`
	First32  hexBytes `json:"first_32_bytes"`
	Checksum hexBytes `json:"checksum"`
}

type caseVector struct {
	Name   string        `json:"name"`
	Blocks []blockVector `json:"blocks"`
}

type blockVector struct {
	Stores []storeVector `json:"stores"`
}

type storeVector struct {
	Store    string         `json:"store"`
	Changes  []changeVector `json:"changes"`
	Checksum hexBytes       `json:"checksum"`
}

type changeVector struct {
	Key hexBytes  `json:"key"`
	Old *hexBytes `json:"old"`
	New *hexBytes `json:"new"`
}

func (c changeVector) change() flat.Change {
	value := func(h *hexBytes) flat.Value {
		if h == nil {
			return flat.Value{}
		}
		return flat.Value{Present: true, Bytes: *h}
	}
	return flat.Change{Key: c.Key, Old: value(c.Old), New: value(c.New)}
}

func (s storeVector) delta() flat.StoreDelta {
	d := flat.StoreDelta{Store: s.Store}
	for _, c := range s.Changes {
		d.Changes = append(d.Changes, c.change())
	}
	return d
}

// vectorInputs returns the vectors without their digests.
func vectorInputs() vectors {
	val := func(s string) *hexBytes { h := hexBytes(s); return &h }
	set := func(key string, before, after *hexBytes) changeVector {
		return changeVector{Key: hexBytes(key), Old: before, New: after}
	}
	block := func(stores ...storeVector) blockVector { return blockVector{Stores: stores} }
	in := func(store string, changes ...changeVector) storeVector {
		return storeVector{Store: store, Changes: changes}
	}
	pattern := func(n int) string {
		b := make([]byte, n)
		for i := range b {
			b[i] = byte(i % 251)
		}
		return string(b)
	}
	var create, overwrite, remove []changeVector
	for i := range 200 {
		key := string(binary.BigEndian.AppendUint32(nil, uint32(i)))
		before, after := val(fmt.Sprintf("old-%d", i)), val(fmt.Sprintf("new-%d", i))
		create = append(create, set(key, nil, before))
		overwrite = append(overwrite, set(key, before, after))
		remove = append(remove, set(key, after, nil))
	}
	return vectors{
		Comment: "record = record_prefix | u64be(len(store)) | store | u64be(len(key)) | key | u64be(len(value)) | value. " +
			"contribution = first 2048 bytes of BLAKE3 XOF(record), as 1024 little-endian u16 lanes. " +
			"summary = lane-wise wrapping sum over live records. checksum = BLAKE3-256(summary). " +
			"In records, checksum is for a store holding only that record. " +
			"In cases, each store starts empty and checksum is its state after the block. " +
			"null means absent, and an empty string is a present empty value.",
		RecordPrefix: RecordPrefix,
		Records: []recordVector{
			{Name: "simple", Store: "bank", Key: hexBytes("a"), Value: hexBytes("100")},
			{Name: "empty value", Store: "bank", Key: hexBytes("a"), Value: hexBytes{}},
			{Name: "empty key", Store: "bank", Key: hexBytes{}, Value: hexBytes("100")},
			{Name: "all empty", Store: "", Key: hexBytes{}, Value: hexBytes{}},
			{Name: "key and value boundary", Store: "bank", Key: hexBytes("a1"), Value: hexBytes("00")},
			{Name: "store and key boundary", Store: "banka", Key: hexBytes{}, Value: hexBytes("100")},
			{Name: "zero and high bytes", Store: "evm", Key: hexBytes("\x00\xff\x00"), Value: hexBytes("\xff\x00")},
			{Name: "record of 1024 bytes", Store: "wasm", Key: hexBytes("k"), Value: hexBytes(pattern(1024 - 44))},
			{Name: "record of 1025 bytes", Store: "wasm", Key: hexBytes("k"), Value: hexBytes(pattern(1025 - 44))},
			{Name: "record of several chunks", Store: "wasm", Key: hexBytes("code"), Value: hexBytes(pattern(5000))},
		},
		Cases: []caseVector{
			{Name: "transfer with an untouched record", Blocks: []blockVector{
				block(in("bank", set("alice", nil, val("100")), set("bob", nil, val("50")), set("carol", nil, val("25")))),
				block(in("bank", set("alice", val("100"), val("90")), set("bob", val("50"), val("60")))),
			}},
			{Name: "empty value is not absence", Blocks: []blockVector{
				block(in("bank", set("a", nil, val("")))),
				block(in("bank", set("a", val(""), val("1")))),
				block(in("bank", set("a", val("1"), val("")))),
				block(in("bank", set("a", val(""), nil))),
			}},
			{Name: "same records in two stores", Blocks: []blockVector{
				block(in("bank", set("a", nil, val("1"))), in("wasm", set("a", nil, val("1")))),
				block(in("bank", set("a", val("1"), val("2")))),
				block(in("bank", set("a", val("2"), nil)), in("wasm", set("a", val("1"), val("2")))),
			}},
			{Name: "overwrite and revert", Blocks: []blockVector{
				block(in("evm", set("k", nil, val("v1")))),
				block(in("evm", set("k", val("v1"), val("v2")))),
				block(in("evm", set("k", val("v2"), val("v1")))),
			}},
			{Name: "200 keys created, overwritten and deleted", Blocks: []blockVector{
				block(in("wasm", create...)), block(in("wasm", overwrite...)), block(in("wasm", remove...)),
			}},
		},
	}
}

func fillVectors(v *vectors) {
	digest := func(s *Summary) hexBytes { sum := s.Checksum(); return sum[:] }
	v.EmptyChecksum = digest(&Summary{})
	for i := range v.Records {
		r := &v.Records[i]
		var s Summary
		s.Add(r.Store, r.Key, r.Value)
		r.First32, r.Checksum = s[:32], digest(&s)
	}
	for _, c := range v.Cases {
		sums := map[string]*Summary{}
		for _, b := range c.Blocks {
			for i := range b.Stores {
				st := &b.Stores[i]
				if sums[st.Store] == nil {
					sums[st.Store] = new(Summary)
				}
				sums[st.Store].Apply(st.delta())
				st.Checksum = digest(sums[st.Store])
			}
		}
	}
}

func TestVectors(t *testing.T) {
	want := vectorInputs()
	fillVectors(&want)
	encoded, err := json.MarshalIndent(want, "", " ")
	if err != nil {
		t.Fatal(err)
	}
	encoded = append(encoded, '\n')
	if *update {
		if err := os.WriteFile(vectorsPath, encoded, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	committed, err := os.ReadFile(vectorsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(committed, encoded) {
		t.Fatal("vectors changed: the record encoding or the hash is different")
	}

	// Decode the file the way another implementation would, and check every
	// block of every case against a full scan of the live records.
	var got vectors
	if err := json.Unmarshal(committed, &got); err != nil {
		t.Fatal(err)
	}
	for _, c := range got.Cases {
		live := memReader{}
		for n, b := range c.Blocks {
			for _, st := range b.Stores {
				live.apply(st.delta())
				s, err := Scan(live, st.Store)
				if err != nil {
					t.Fatal(err)
				}
				if sum := s.Checksum(); !bytes.Equal(sum[:], st.Checksum) {
					t.Errorf("%s: block %d store %s: scan differs from the delta", c.Name, n, st.Store)
				}
			}
		}
	}
}

// TestReferenceVectors checks digests that this package did not compute, so the
// file has no -update flag.
func TestReferenceVectors(t *testing.T) {
	file, err := os.ReadFile("testdata/reference.json")
	if err != nil {
		t.Fatal(err)
	}
	var want, got vectors
	if err := errors.Join(json.Unmarshal(file, &want), json.Unmarshal(file, &got)); err != nil {
		t.Fatal(err)
	}
	if want.RecordPrefix != RecordPrefix || len(want.Records) == 0 || len(want.Cases) == 0 {
		t.Fatal("reference.json is incomplete")
	}
	fillVectors(&got)
	if !bytes.Equal(got.EmptyChecksum, want.EmptyChecksum) {
		t.Error("the empty checksum differs")
	}
	for i, r := range want.Records {
		if g := got.Records[i]; !bytes.Equal(g.First32, r.First32) || !bytes.Equal(g.Checksum, r.Checksum) {
			t.Errorf("record %q differs", r.Name)
		}
	}
	for i, c := range want.Cases {
		for n, b := range c.Blocks {
			for k, st := range b.Stores {
				if !bytes.Equal(got.Cases[i].Blocks[n].Stores[k].Checksum, st.Checksum) {
					t.Fatalf("%s: block %d store %s differs", c.Name, n, st.Store)
				}
			}
		}
	}
}

func TestVectorChecksumsDiffer(t *testing.T) {
	v := vectorInputs()
	fillVectors(&v)
	seen := map[string]string{string(v.EmptyChecksum): "empty store"}
	for _, r := range v.Records {
		if other, ok := seen[string(r.Checksum)]; ok {
			t.Errorf("%s and %s have the same checksum", r.Name, other)
		}
		seen[string(r.Checksum)] = r.Name
	}
}

// memReader is an in-memory flat.Reader: store -> key -> value.
type memReader map[string]map[string][]byte

func (m memReader) apply(d flat.StoreDelta) {
	if m[d.Store] == nil {
		m[d.Store] = map[string][]byte{}
	}
	for _, c := range d.Changes {
		if c.New.Present {
			m[d.Store][string(c.Key)] = c.New.Bytes
		} else {
			delete(m[d.Store], string(c.Key))
		}
	}
}

func (m memReader) Height() int64 { return 0 }
func (m memReader) Close() error  { return nil }

func (m memReader) Get(store string, key []byte) (flat.Value, error) {
	v, ok := m[store][string(key)]
	return flat.Value{Present: ok, Bytes: v}, nil
}

func (m memReader) Iterator(store string, _, _ []byte, _ bool) (flat.Iterator, error) {
	return &memIterator{keys: slices.Sorted(maps.Keys(m[store])), values: m[store]}, nil
}

type memIterator struct {
	keys     []string
	values   map[string][]byte
	err      error
	closeErr error
}

func (it *memIterator) Valid() bool   { return len(it.keys) > 0 }
func (it *memIterator) Next()         { it.keys = it.keys[1:] }
func (it *memIterator) Key() []byte   { return []byte(it.keys[0]) }
func (it *memIterator) Value() []byte { return it.values[it.keys[0]] }
func (it *memIterator) Error() error  { return it.err }
func (it *memIterator) Close() error  { return it.closeErr }

func randomBytes(r *rand.Rand, maxLen int) []byte {
	b := make([]byte, r.IntN(maxLen+1))
	for i := range b {
		b[i] = byte(r.Uint32())
	}
	return b
}

// TestRandomBlocksMatchScan applies random blocks, some large enough for
// parallel workers, and compares each result with a full scan.
func TestRandomBlocksMatchScan(t *testing.T) {
	r := rand.New(rand.NewPCG(1, 2))
	live := memReader{"wasm": {}}
	var s Summary
	for height := range 40 {
		keys := map[string]bool{}
		for range 1 + r.IntN(600) {
			keys[string(randomBytes(r, 2))] = true
		}
		d := flat.StoreDelta{Store: "wasm"}
		for _, k := range slices.Sorted(maps.Keys(keys)) {
			before, _ := live.Get("wasm", []byte(k))
			after := flat.Value{Present: true, Bytes: randomBytes(r, 1500)}
			if r.IntN(3) == 0 {
				after = flat.Value{}
			}
			d.Changes = append(d.Changes, flat.Change{Key: []byte(k), Old: before, New: after})
		}
		s.Apply(d)
		live.apply(d)
		want, err := Scan(live, "wasm")
		if err != nil {
			t.Fatal(err)
		}
		if s != want {
			t.Fatalf("height %d: summary differs from a full scan", height)
		}
	}
}

func FuzzLaneArithmetic(f *testing.F) {
	f.Add([]byte{0xff, 0xff, 0, 0, 0, 0x80, 1, 0}, []byte{1, 0, 0xff, 0xff, 0, 0x80, 0xff, 0xff})
	f.Add([]byte{}, bytes.Repeat([]byte{0xff}, Size))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		var x, y Summary
		copy(x[:], a)
		copy(y[:], b)
		sum, diff := x, x
		sum.add(&y)
		diff.sub(&y)
		for i := 0; i < Size; i += 2 {
			p, q := binary.LittleEndian.Uint16(x[i:]), binary.LittleEndian.Uint16(y[i:])
			if got := binary.LittleEndian.Uint16(sum[i:]); got != p+q {
				t.Fatalf("lane %d: %d + %d = %d", i/2, p, q, got)
			}
			if got := binary.LittleEndian.Uint16(diff[i:]); got != p-q {
				t.Fatalf("lane %d: %d - %d = %d", i/2, p, q, got)
			}
		}
	})
}

func TestMergeDisjointRanges(t *testing.T) {
	var all, low, high Summary
	for i := range 10 {
		key := []byte{byte(i)}
		all.Add("bank", key, key)
		if i < 5 {
			low.Add("bank", key, key)
		} else {
			high.Add("bank", key, key)
		}
	}
	low.Merge(&high)
	if low != all {
		t.Fatal("merged ranges differ from one scan")
	}
}

func TestBuilderRejectsRepeatedAndUnorderedKeys(t *testing.T) {
	b := NewBuilder("bank")
	if err := b.Add(nil, []byte("empty key")); err != nil {
		t.Fatal(err)
	}
	if err := b.Add(nil, nil); !errors.Is(err, flat.ErrCorrupt) {
		t.Fatalf("repeated empty key: %v", err)
	}
	if err := b.Add([]byte("b"), nil); err != nil {
		t.Fatal(err)
	}
	before := b.Summary()
	for _, key := range []string{"b", "a", ""} {
		if err := b.Add([]byte(key), nil); !errors.Is(err, flat.ErrCorrupt) {
			t.Fatalf("key %q after b: %v", key, err)
		}
	}
	if b.Summary() != before {
		t.Fatal("a rejected record changed the summary")
	}
}

type failingReader struct {
	memReader
	it memIterator
}

func (r failingReader) Iterator(string, []byte, []byte, bool) (flat.Iterator, error) {
	return &r.it, nil
}

func TestScanReportsIteratorErrors(t *testing.T) {
	broken := errors.New("broken")
	for name, it := range map[string]memIterator{"read": {err: broken}, "close": {closeErr: broken}} {
		if _, err := Scan(failingReader{it: it}, "bank"); !errors.Is(err, broken) {
			t.Errorf("%s error was lost: %v", name, err)
		}
	}
}

func TestScanRejectsRepeatedAndUnorderedKeys(t *testing.T) {
	values := map[string][]byte{}
	for _, keys := range [][]string{{"a", "a"}, {"", ""}, {"b", "a"}} {
		it := memIterator{keys: keys, values: values}
		if _, err := Scan(failingReader{it: it}, "bank"); !errors.Is(err, flat.ErrCorrupt) {
			t.Errorf("keys %q: %v", keys, err)
		}
	}
	// The repeated key is in a later batch than the first one.
	var keys []string
	for i := range scanBatchRecords {
		keys = append(keys, fmt.Sprintf("%04d", i))
	}
	it := memIterator{keys: append(keys, keys[len(keys)-1]), values: values}
	if _, err := Scan(failingReader{it: it}, "bank"); !errors.Is(err, flat.ErrCorrupt) {
		t.Errorf("repeated key across batches: %v", err)
	}
}

func TestVerifyFindsOneAlteredRecordPerStore(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	live := memReader{"empty": {}}
	want := map[string]Summary{"empty": {}}
	for _, store := range []string{"bank", "evm", "wasm"} {
		live[store] = map[string][]byte{}
		var s Summary
		for i := range 700 {
			key, value := binary.BigEndian.AppendUint32(nil, uint32(i)), randomBytes(r, 400)
			live[store][string(key)] = value
			s.Add(store, key, value)
		}
		want[store] = s
	}
	if err := Verify(live, want); err != nil {
		t.Fatal(err)
	}
	key := string(binary.BigEndian.AppendUint32(nil, 300))
	expect := func(what, store string) {
		t.Helper()
		err := Verify(live, want)
		if !errors.Is(err, flat.ErrCorrupt) || !strings.Contains(err.Error(), fmt.Sprintf("store %q", store)) {
			t.Errorf("%s in %s: %v", what, store, err)
		}
	}
	for store, records := range live {
		if store == "empty" {
			continue
		}
		original := records[key]
		records[key] = append(bytes.Clone(original), 0)
		expect("altered value", store)
		delete(records, key)
		expect("missing record", store)
		records[key] = original
	}
	live["empty"]["k"] = nil
	expect("extra record", "empty")
	delete(live["empty"], "k")

	// With several damaged stores, the first in name order is named.
	delete(live["wasm"], key)
	delete(live["bank"], key)
	expect("missing record", "bank")
}

func TestDecode(t *testing.T) {
	var s Summary
	s.Add("bank", []byte("a"), []byte("1"))
	got, err := Decode(s[:])
	if err != nil || got != s {
		t.Fatalf("round trip: %v", err)
	}
	for _, n := range []int{0, Size - 1, Size + 1} {
		if _, err := Decode(make([]byte, n)); !errors.Is(err, flat.ErrCorrupt) {
			t.Errorf("%d bytes: %v", n, err)
		}
	}
}

func overwrites(n int) flat.StoreDelta {
	d := flat.StoreDelta{Store: "wasm"}
	for i := range n {
		key := make([]byte, 32)
		binary.BigEndian.PutUint64(key, uint64(i))
		before, after := make([]byte, 128), make([]byte, 128)
		after[0] = 1
		d.Changes = append(d.Changes, flat.Change{
			Key: key, Old: flat.Value{Present: true, Bytes: before}, New: flat.Value{Present: true, Bytes: after},
		})
	}
	return d
}

func BenchmarkApply(b *testing.B) {
	for _, n := range []int{1, 128, 1024} {
		d := overwrites(n)
		run := func(name string, apply func(*Summary)) {
			b.Run(fmt.Sprintf("%s/keys=%d", name, n), func(b *testing.B) {
				b.ReportAllocs()
				var s Summary
				for b.Loop() {
					apply(&s)
				}
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/key")
			})
		}
		run("serial", func(s *Summary) { s.apply(d.Store, d.Changes) })
		run("apply", func(s *Summary) { s.Apply(d) })
	}
}

func BenchmarkScan(b *testing.B) {
	const n = 100_000
	live := memReader{}
	live.apply(overwrites(n))
	b.Run("one goroutine", func(b *testing.B) {
		for b.Loop() {
			it, _ := live.Iterator("wasm", nil, nil, false)
			builder := NewBuilder("wasm")
			for ; it.Valid(); it.Next() {
				if err := builder.Add(it.Key(), it.Value()); err != nil {
					b.Fatal(err)
				}
			}
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/record")
	})
	b.Run("scan", func(b *testing.B) {
		for b.Loop() {
			if _, err := Scan(live, "wasm"); err != nil {
				b.Fatal(err)
			}
		}
		b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*n), "ns/record")
	})
}

func BenchmarkParts(b *testing.B) {
	key, value := make([]byte, 32), make([]byte, 128)
	b.Run("expand", func(b *testing.B) {
		w := getWorker()
		for b.Loop() {
			w.expand("wasm", key, value)
		}
	})
	b.Run("mix", func(b *testing.B) {
		var s, c Summary
		for b.Loop() {
			s.add(&c)
		}
	})
	b.Run("checksum", func(b *testing.B) {
		var s Summary
		b.ReportAllocs()
		for b.Loop() {
			s.Checksum()
		}
	})
}
