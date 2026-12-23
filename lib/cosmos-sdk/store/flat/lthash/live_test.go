package lthash

import (
	"bufio"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble"
	"github.com/cockroachdb/pebble/vfs"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

func TestVerifyLive(t *testing.T) {
	db, err := pebble.Open("", &pebble.Options{FS: vfs.NewMem()})
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	expect := func(what, text string) {
		t.Helper()
		if err := VerifyLive(db); !errors.Is(err, flat.ErrCorrupt) || !strings.Contains(err.Error(), text) {
			t.Errorf("%s: %v", what, err)
		}
	}
	expect("empty database", "no store summaries")

	// "a" and "a\x00" are neighbors in the flat key space.
	stores := []string{"a", "a\x00", "wasm"}
	key := binary.BigEndian.AppendUint32(nil, 300)
	for _, store := range stores {
		var s Summary
		for i := range 700 {
			k := binary.BigEndian.AppendUint32(nil, uint32(i))
			check(db.Set(flat.LiveKey(store, k), k, nil))
			s.Add(store, k, k)
		}
		check(db.Set(flat.SummaryKey(store), s[:], nil))
	}
	check(db.Set(flat.SummaryKey("empty"), make([]byte, Size), nil))
	// Other namespaces do not count.
	check(db.Set(flat.HistoryKey("wasm", key, 3), []byte{0}, nil))
	check(db.Set(flat.MetaKey("import/complete"), nil, nil))
	check(VerifyLive(db))

	for _, store := range stores {
		live := flat.LiveKey(store, key)
		check(db.Set(live, []byte("altered"), nil))
		expect("altered value", strconv.Quote(store))
		check(db.Delete(live, nil))
		expect("missing record", strconv.Quote(store))
		check(db.Set(live, key, nil))
	}
	for _, store := range []string{"empty", "unknown"} {
		check(db.Set(flat.LiveKey(store, nil), nil, nil))
		expect("extra record", strconv.Quote(store))
		check(db.Delete(flat.LiveKey(store, nil), nil))
	}
	check(VerifyLive(db))

	check(db.DeleteRange(flat.LiveKey("wasm", nil), liveEnd("wasm"), nil))
	expect("store emptied", "wasm")
	check(db.Set(flat.SummaryKey("wasm"), []byte("short"), nil))
	expect("damaged summary", "wasm")
}

// BenchmarkVerifyLive checks the database in FLAT_DB. If the directory does not
// exist, it is first filled from the Wasm export in WASM_JSONL and 5,000,000
// generated records.
func BenchmarkVerifyLive(b *testing.B) {
	dir := os.Getenv("FLAT_DB")
	if dir == "" {
		b.Skip("set FLAT_DB")
	}
	if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
		fillBenchmarkDB(b, dir)
	}
	db, err := pebble.Open(dir, &pebble.Options{ReadOnly: true})
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	b.Run("verify", func(b *testing.B) {
		for b.Loop() {
			if err := VerifyLive(db); err != nil {
				b.Fatal(err)
			}
		}
	})
	// The limit set by the one goroutine that reads.
	b.Run("read only", func(b *testing.B) {
		for b.Loop() {
			it, err := db.NewIter(&pebble.IterOptions{UpperBound: []byte{flat.NSLive + 1}})
			if err != nil {
				b.Fatal(err)
			}
			it.First()
			batches := make(chan []flat.Change, 1)
			done := make(chan int)
			go func() {
				n := 0
				for batch := range batches {
					n += len(batch)
				}
				done <- n
			}()
			err = readBatches(context.Background(), liveIterator{it, 0}, "", batches)
			close(batches)
			n := <-done
			if err := errors.Join(err, it.Close()); err != nil {
				b.Fatal(err)
			}
			b.ReportMetric(float64(n), "records")
		}
	})
}

func fillBenchmarkDB(b *testing.B, dir string) {
	db, err := pebble.Open(dir, &pebble.Options{DisableWAL: true, MemTableSize: 64 << 20})
	if err != nil {
		b.Fatal(err)
	}
	put := func(s *Summary, store string, key, value []byte) {
		s.Add(store, key, value)
		if err := db.Set(flat.LiveKey(store, key), value, pebble.NoSync); err != nil {
			b.Fatal(err)
		}
	}
	f, err := os.Open(os.Getenv("WASM_JSONL"))
	if err != nil {
		b.Fatal(err)
	}
	defer f.Close()
	var wasm, evm Summary
	for dec := json.NewDecoder(bufio.NewReaderSize(f, 1<<20)); dec.More(); {
		var row struct {
			Type, Store string
			Key, Value  []byte
		}
		if err := dec.Decode(&row); err != nil {
			b.Fatal(err)
		}
		if row.Type == "entry" {
			put(&wasm, row.Store, row.Key, row.Value)
		}
	}
	// 53-byte keys and 32-byte values, like contract storage slots.
	var seed [32]byte
	key := make([]byte, 53)
	for i := range uint64(5_000_000) {
		binary.BigEndian.PutUint64(key[1:], i/500*0x9E3779B97F4A7C15)
		binary.BigEndian.PutUint64(key[45:], i*0xBF58476D1CE4E5B9)
		binary.BigEndian.PutUint64(seed[24:], i)
		put(&evm, "evm", key, seed[:])
	}
	for store, s := range map[string]*Summary{"wasm": &wasm, "evm": &evm} {
		if err := db.Set(flat.SummaryKey(store), s[:], pebble.NoSync); err != nil {
			b.Fatal(err)
		}
	}
	if err := errors.Join(db.Flush(), db.Close()); err != nil {
		b.Fatal(err)
	}
}
