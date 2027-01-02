package main

import (
	"fmt"
	"os"

	"google.golang.org/protobuf/encoding/protowire"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
)

// Read records what Go's codec makes of one message, as it does for messages
// and queries from contracts.
type Read struct {
	Type string  `json:"type"`
	Sent []byte  `json:"sent"`
	Go   *[]byte `json:"go"` // encoded again, or null when Go refuses it
}

// read returns false when Go gives no answer that could be compared.
func (g *gen) read(name string, bz []byte) (r Read, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	msg := newMessage(name)
	if err := g.cfg.Codec.Unmarshal(bz, msg.(codec.ProtoMarshaler)); err != nil {
		return Read{name, bz, nil}, true
	}
	again, ok := tryMarshal(msg)
	if !ok {
		return Read{}, false
	}
	if again == nil {
		again = []byte{}
	}
	return Read{name, bz, &again}, true
}

// long writes a varint longer than needed: padded to any length up to eleven
// bytes, of which ten are allowed, or with bits above 64, which the generated
// code drops.
func (g *gen) long(v uint64) []byte {
	if g.rng.Intn(2) == 0 {
		out := varint(v)
		for n := g.rng.Intn(12); len(out) < n; {
			out[len(out)-1] |= 0x80
			out = append(out, 0)
		}
		return out
	}
	out := make([]byte, 10)
	for i := range 9 {
		out[i] = byte(v>>(7*i)) | 0x80
	}
	out[9] = byte(v>>63) | byte(1+g.rng.Intn(63))<<1
	return out
}

// unknown makes a field that no message has.
func (g *gen) unknown() []byte {
	const num = 15000
	return pick(g,
		field(num, 0, g.long(5)...), field(num, 1, make([]byte, 8)...),
		sized(num, []byte("a\xff")), field(num, 5, make([]byte, 4)...),
		join(field(num, 3), field(1, 0, 1), field(num, 4)),
		join(field(num, 3), field(1, 0, 1), field(num+1, 4)),
		join(field(num, 3), field(1, 0, 1)), field(num, 4), field(0, 0, 1),
	)
}

// damage changes one field, or a field inside it, in a way that the generated
// code and strict readers can see differently.
func (g *gen) damage(bz []byte) []byte {
	fields := [][]byte{}
	for rest := bz; len(rest) > 0; {
		_, _, n := protowire.ConsumeField(rest)
		if n < 0 {
			return g.mutate(bz)
		}
		fields = append(fields, rest[:n])
		rest = rest[n:]
	}
	if len(fields) == 0 {
		return g.unknown()
	}
	i := g.rng.Intn(len(fields))
	num, wire, n := protowire.ConsumeTag(fields[i])
	tag, value := fields[i][:n], fields[i][n:]
	switch g.rng.Intn(7) {
	case 0:
		g.damaged["long tag"]++
		fields[i] = join(g.long(protowire.EncodeTag(num, wire)), value)
	case 1:
		if wire == protowire.VarintType || wire == protowire.BytesType {
			g.damaged["long value or length"]++
			v, n := protowire.ConsumeVarint(value)
			fields[i] = join(tag, g.long(v), value[n:])
		}
	case 2:
		g.damaged["unknown field or group"]++
		fields[i] = join(g.unknown(), fields[i])
	case 3:
		g.damaged["field twice"]++
		fields = append(fields, fields[i])
	case 4:
		g.damaged["bytes changed or cut"]++
		return g.mutate(bz)
	default:
		if wire == protowire.BytesType {
			inner, _ := protowire.ConsumeBytes(value)
			fields[i] = sized(uint64(num), g.damage(inner))
		}
	}
	return join(fields...)
}

func (g *gen) reads(perType int) []Read {
	names := map[string]bool{}
	for _, name := range queryRequests() {
		names[name] = true
	}
	for _, url := range g.schema.Interfaces[msgInterface] {
		names[url[1:]] = true
	}
	out := []Read{}
	skipped := map[string]int{}
	g.damaged = map[string]int{}
	for _, name := range sortedKeys(names) {
		for range perType {
			bz := g.message(name, 0).Value
			for range g.rng.Intn(4) {
				bz = g.damage(bz)
			}
			if r, ok := g.read(name, bz); ok {
				out = append(out, r)
			} else {
				skipped[name]++
			}
		}
	}
	fmt.Fprintln(os.Stderr, "messages without an answer from Go:", skipped)
	fmt.Fprintln(os.Stderr, "damage done:", g.damaged)
	return out
}
