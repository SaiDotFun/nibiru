package xbankjson

import (
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	dbm "github.com/cometbft/cometbft-db"
)

type record struct{ key, value []byte }

// Two contracts ran the same operations, one per layout. Converting the
// records of the first must give the records of the second.
func TestConvertedStateEqualsNativeState(t *testing.T) {
	bz, err := os.ReadFile("testdata/conversion.json")
	require.NoError(t, err)
	var vectors struct{ Old, New [][2]string }
	require.NoError(t, json.Unmarshal(bz, &vectors))

	decode := func(text string) []byte {
		bz, err := hex.DecodeString(text)
		require.NoError(t, err)
		return bz
	}
	var got [][2]string
	sink := Records(func(key, value []byte) error {
		got = append(got, [2]string{string(key), string(value)})
		return nil
	})
	for _, kv := range vectors.Old {
		// Named minters are JSON in both layouts, under different keys. They
		// have no Go record, so instantiation writes them.
		if key := decode(kv[0]); !bytes.HasPrefix(key, []byte("minter/")) {
			require.NoError(t, sink(key, decode(kv[1])))
		}
	}
	sort.Slice(got, func(i, j int) bool { return got[i][0] < got[j][0] })

	var want [][2]string
	for _, kv := range vectors.New {
		if key := decode(kv[0]); !bytes.HasPrefix(key, []byte("\x00\x06minter")) {
			want = append(want, [2]string{string(key), string(decode(kv[1]))})
		}
	}
	require.NotEmpty(t, want)
	require.Len(t, got, len(want))
	for i := range want {
		require.Equal(t, want[i][0], got[i][0])
		if strings.HasPrefix(want[i][0], "\x00\x08metadata") {
			// Go always escapes U+2028, and Rust never does.
			require.JSONEq(t, want[i][1], got[i][1])
		} else {
			require.Equal(t, want[i][1], got[i][1])
		}
	}
}

// The Go keeper's records before and after x-bank's replay vectors, converted
// for `matches_the_go_keeper` in src/vectors_test.rs. Rewrite with
// UPDATE_TESTDATA=1.
func TestConvertedKeeperVectors(t *testing.T) {
	bz, err := os.ReadFile("../x-bank/testdata/vectors.json")
	require.NoError(t, err)
	var vectors struct{ Initial, Final map[string]string }
	require.NoError(t, json.Unmarshal(bz, &vectors))
	convertAll := func(old map[string]string) map[string]string {
		converted := map[string]string{}
		sink := Records(func(key, value []byte) error {
			converted[hex.EncodeToString(key)] = hex.EncodeToString(value)
			return nil
		})
		for key, value := range old {
			rawKey, err := hex.DecodeString(key)
			require.NoError(t, err)
			rawValue, err := hex.DecodeString(value)
			require.NoError(t, err)
			require.NoError(t, sink(rawKey, rawValue))
		}
		require.Len(t, converted, len(old))
		return converted
	}
	got, err := json.MarshalIndent(map[string]any{
		"initial": convertAll(vectors.Initial), "final": convertAll(vectors.Final),
	}, "", " ")
	require.NoError(t, err)
	const path = "testdata/keeper.json"
	if os.Getenv("UPDATE_TESTDATA") != "" {
		require.NoError(t, os.WriteFile(path, got, 0o644))
	}
	want, err := os.ReadFile(path)
	require.NoError(t, err)
	require.Equal(t, string(want), string(got))
}

func TestConvertRejects(t *testing.T) {
	addr := bytes.Repeat([]byte{7}, 20)
	balance := append(banktypes.CreateAccountBalancesPrefix(addr), "unibi"...)
	badText, err := (&banktypes.Metadata{Base: "abc", Name: "\xff"}).Marshal()
	require.NoError(t, err)
	for name, rec := range map[string]record{
		"empty key":        {nil, []byte("1")},
		"unknown prefix":   {[]byte{0x11, 1}, []byte("1")},
		"zero amount":      {balance, []byte("0")},
		"negative amount":  {balance, []byte("-5")},
		"legacy coin":      {balance, []byte("\n\x05unibi\x12\x015")},
		"short address":    {[]byte{0x02, 20, 7}, []byte("1")},
		"no address":       {[]byte{0x02}, []byte("1")},
		"holder, no denom": {[]byte("\x03unibi"), []byte{0}},
		"wei value length": {[]byte("\x0fnibi1x\x00"), []byte("1")},
		"wei address":      {[]byte("\x0fnibi1x\x00"), make([]byte, 32)},
		"metadata bytes":   {[]byte("\x01abc"), []byte{0xff}},
		"metadata text":    {[]byte("\x01abc"), badText},
	} {
		t.Run(name, func(t *testing.T) {
			err := Records(func(_, _ []byte) error { return nil })(rec.key, rec.value)
			require.Error(t, err)
		})
	}
}

// Writes balances and their index into the Wasm store on disk, as an upgrade
// does, then reads every record back to check it.
//
//	go test ./wasm-contracts/x-bank-json -run '^$' -bench Activation -benchtime 1x
func BenchmarkActivation(b *testing.B) {
	const count = 1_000_000 // half balances, half index records
	prefix := append([]byte{0x03}, bytes.Repeat([]byte{9}, 32)...)
	each := func(emit func(key, value []byte) error) error {
		for _, index := range []bool{false, true} {
			for i := uint32(0); i < count/2; i++ {
				addr := make([]byte, 20)
				// Ascending, as a store walk yields them.
				binary.BigEndian.PutUint32(addr, i*8589)
				binary.BigEndian.PutUint64(addr[8:], uint64(i)*2654435761)
				key := append(banktypes.CreateAccountBalancesPrefix(addr), "unibi"...)
				value := []byte(fmt.Sprint(1_000_000 + uint64(i)*7919))
				if index {
					key = append(banktypes.CreateDenomAddressPrefix("unibi"), 20)
					key, value = append(key, addr...), []byte{0}
				}
				if err := emit(key, value); err != nil {
					return err
				}
			}
		}
		return nil
	}
	same := func(out func(key, value []byte) error) func(key, value []byte) error { return out }
	for _, design := range []struct {
		name    string
		convert func(func(key, value []byte) error) func(key, value []byte) error
	}{{"A", same}, {"B", Records}} {
		b.Run(design.name+"/convert", func(b *testing.B) {
			for n := 0; n < b.N; n++ {
				require.NoError(b, each(design.convert(func(_, _ []byte) error { return nil })))
			}
		})
		b.Run(design.name+"/write", func(b *testing.B) {
			for n := 0; n < b.N; n++ {
				db, err := dbm.NewGoLevelDB("bench", b.TempDir())
				require.NoError(b, err)
				cms := store.NewCommitMultiStore(db)
				key := storetypes.NewKVStoreKey("wasm")
				cms.MountStoreWithDB(key, storetypes.StoreTypeIAVL, db)
				require.NoError(b, cms.LoadLatestVersion())
				kv := cms.GetKVStore(key)
				bytesWritten := 0
				full := func(key []byte) []byte { return append(prefix[:len(prefix):len(prefix)], key...) }

				start := time.Now()
				require.NoError(b, each(design.convert(func(key, value []byte) error {
					bytesWritten += len(key) + len(value)
					kv.Set(full(key), value)
					return nil
				})))
				b.ReportMetric(time.Since(start).Seconds(), "write-s")

				start = time.Now()
				require.NoError(b, each(design.convert(func(key, value []byte) error {
					if !bytes.Equal(kv.Get(full(key)), value) {
						return fmt.Errorf("record %x differs", key)
					}
					return nil
				})))
				b.ReportMetric(time.Since(start).Seconds(), "check-s")

				start = time.Now()
				cms.Commit()
				b.ReportMetric(time.Since(start).Seconds(), "commit-s")
				b.ReportMetric(float64(bytesWritten)/count, "bytes/record")
				require.NoError(b, db.Close())
			}
		})
	}
}
