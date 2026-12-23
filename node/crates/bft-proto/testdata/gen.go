//go:build ignore

// Writes decode.txt: random messages, valid and damaged, and what the Go code
// reads from them. From the repository root:
//
//	go run node/crates/bft-proto/testdata/gen.go > node/crates/bft-proto/testdata/decode.txt
//
// A larger -n makes more messages for a local run; see src/decode_test.rs.
package main

import (
	"bufio"
	"flag"
	"fmt"
	"math/rand"
	"os"
	"reflect"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/proto"
	_ "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmos/gogoproto/types"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/reflect/protoreflect"

	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/blocksync"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/consensus"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/mempool"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/p2p"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/privval"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/state"
	_ "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/statesync"
)

var (
	r = rand.New(rand.NewSource(1))
	// How often to write something unusual, one in this many.
	odd int
)

func rarely() bool { return odd > 0 && r.Intn(odd) == 0 }

// Numbers of any encoded length.
func varint(v uint64) []byte {
	bz := protowire.AppendVarint(nil, v)
	if rarely() {
		for n := 1 + r.Intn(11); len(bz) < n; {
			bz[len(bz)-1] |= 0x80
			bz = append(bz, byte(r.Intn(2)*r.Intn(128)))
		}
	}
	return bz
}

func number() uint64 {
	switch r.Intn(8) {
	case 0:
		return r.Uint64()
	case 1:
		return uint64(r.Int63n(9)) - 4
	case 2:
		return uint64(r.Uint32()) << r.Intn(9)
	}
	return uint64(r.Intn(4))
}

func chunk(num protoreflect.FieldNumber, value []byte) []byte {
	out := append(varint(uint64(num)<<3|2), varint(uint64(len(value)))...)
	return append(out, value...)
}

func field(f protoreflect.FieldDescriptor, depth int) []byte {
	num := f.Number()
	switch f.Kind() {
	case protoreflect.MessageKind:
		return chunk(num, message(f.Message(), depth+1))
	case protoreflect.BytesKind, protoreflect.StringKind:
		bz := make([]byte, r.Intn(5))
		for i := range bz {
			bz[i] = byte('a' + r.Intn(26))
			if rarely() {
				bz[i] = byte(r.Intn(256))
			}
		}
		return chunk(num, bz)
	}
	if f.IsList() && r.Intn(3) > 0 {
		var bz []byte
		for i := r.Intn(4); i > 0; i-- {
			bz = append(bz, varint(number())...)
		}
		return chunk(num, bz)
	}
	return append(varint(uint64(num)<<3), varint(number())...)
}

func unknown() []byte {
	key := func(wire uint64) []byte { return varint(uint64(100+r.Intn(3))<<3 | wire) }
	switch r.Intn(6) {
	case 0:
		return append(key(0), varint(r.Uint64())...)
	case 1:
		return append(key(1), make([]byte, 8)...)
	case 2:
		return append(key(2), 2, 0xff, 0xff)
	case 3:
		return append(append(key(3), unknown()...), key(4)...)
	case 4:
		return append(key(5), make([]byte, 4)...)
	}
	return key(uint64(r.Intn(8)))
}

func message(m protoreflect.MessageDescriptor, depth int) []byte {
	var out []byte
	fields := m.Fields()
	if fields.Len() == 0 || depth > 9 {
		return nil
	}
	for i := 0; i < fields.Len(); i++ {
		f := fields.Get(r.Intn(fields.Len()))
		if len(out) > 1500 {
			break
		}
		if m.FullName() == "google.protobuf.Timestamp" || m.FullName() == "google.protobuf.Duration" {
			if !rarely() { // most numbers are out of range
				out = append(append(out, varint(uint64(f.Number())<<3)...), varint(uint64(r.Intn(1000)))...)
				continue
			}
		}
		out = append(out, field(f, depth)...)
		if rarely() {
			out = append(out, unknown()...)
		}
	}
	return out
}

func damage(bz []byte) []byte {
	if len(bz) == 0 {
		return bz
	}
	i := r.Intn(len(bz))
	switch r.Intn(3) {
	case 0:
		bz[i] = byte(r.Intn(256))
	case 1:
		return bz[:i]
	case 2:
		bz[i] ^= 1 << r.Intn(8)
	}
	return bz
}

func main() {
	n := flag.Int("n", 70, "messages of each type")
	seed := flag.Int64("seed", 1, "random seed")
	flag.Parse()
	r = rand.New(rand.NewSource(*seed))
	out := bufio.NewWriter(os.Stdout)
	defer out.Flush()
	for _, name := range []string{
		"blocksync.Message", "consensus.Message", "consensus.TimedWALMessage", "mempool.Message",
		"p2p.AuthSigMessage", "p2p.DefaultNodeInfo", "p2p.Message", "p2p.Packet", "privval.Message",
		"state.State", "statesync.Message", "types.Block", "types.Evidence", "types.ExtendedCommit",
		"types.LightBlock", "types.Part", "types.Proposal", "types.Vote",
		"google.protobuf.BytesValue",
	} {
		if !strings.HasPrefix(name, "google.") {
			name = "tendermint." + name
		}
		d, err := proto.HybridResolver.FindDescriptorByName(protoreflect.FullName(name))
		if err != nil {
			panic(err)
		}
		for i := 0; i < *n; i++ {
			odd = []int{0, 60, 12}[i%3]
			bz := message(d.(protoreflect.MessageDescriptor), 0)
			if i%5 == 0 {
				bz = damage(bz)
			}
			if len(bz) == 0 {
				continue
			}
			msg := reflect.New(proto.MessageType(name).Elem()).Interface().(proto.Message)
			result := "error"
			if err := proto.Unmarshal(bz, msg); err == nil {
				again, err := proto.Marshal(msg)
				if err != nil {
					panic(err)
				}
				if len(again) == 0 {
					continue // nothing to compare
				}
				result = fmt.Sprintf("%x", again)
			}
			fmt.Fprintf(out, "%s %x %s\n", name, bz, result)
		}
	}
}
