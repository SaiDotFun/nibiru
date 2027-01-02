package flat

import (
	"bytes"
	"testing"
)

func FuzzEscapedOrder(f *testing.F) {
	f.Add([]byte{}, []byte{0})
	f.Add([]byte{0}, []byte{0, 0})
	f.Add([]byte("a"), []byte("a\x00b"))
	f.Fuzz(func(t *testing.T, a, b []byte) {
		ea, eb := AppendEscaped(nil, a), AppendEscaped(nil, b)
		if bytes.Compare(a, b) != bytes.Compare(ea, eb) {
			t.Fatalf("order changed: %x %x", a, b)
		}
		got, rest, err := CutEscaped(append(ea, 'z'))
		if err != nil || !bytes.Equal(got, a) || string(rest) != "z" {
			t.Fatalf("round trip %x: %x %q %v", a, got, rest, err)
		}
	})
}

func TestHistoryKeysSortByHeightWithinKey(t *testing.T) {
	keys := [][]byte{
		HistoryKey("bank", []byte("a"), 2),
		HistoryKey("bank", []byte("a"), 256),
		HistoryKey("bank", []byte("a\x00"), 1),
		HistoryKey("bank", []byte("ab"), 1),
		HistoryKey("bank2", []byte("a"), 1),
	}
	for i := 1; i < len(keys); i++ {
		if bytes.Compare(keys[i-1], keys[i]) >= 0 {
			t.Fatalf("keys %d and %d are out of order", i-1, i)
		}
	}
}

func TestValueDistinguishesAbsentAndEmpty(t *testing.T) {
	for _, v := range []Value{{}, {Present: true}, {Present: true, Bytes: []byte{0}}} {
		got, err := DecodeValue(EncodeValue(v))
		if err != nil || got.Present != v.Present || !bytes.Equal(got.Bytes, v.Bytes) {
			t.Fatalf("%+v became %+v, %v", v, got, err)
		}
	}
	if _, err := DecodeValue(nil); err == nil {
		t.Fatal("empty encoding must be rejected")
	}
}
