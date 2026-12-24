// Package badaddr damages account addresses for the random test cases.
package badaddr

import (
	"math/rand"
	"strings"

	"github.com/cosmos/btcutil/bech32"
)

func encode(prefix string, groups []byte) string {
	text, err := bech32.Encode(prefix, groups)
	if err != nil {
		panic(err)
	}
	return text
}

func groups(addr []byte) []byte {
	out, err := bech32.ConvertBits(addr, 8, 5, true)
	if err != nil {
		panic(err)
	}
	return out
}

// Random returns a text close to that of addr. Most are invalid. Checksums
// are right unless the damage is to the text itself.
func Random(r *rand.Rand, addr []byte) string {
	good := encode("nibi", groups(addr))
	switch r.Intn(14) {
	case 0:
		return encode("nibi", append(groups(addr), 0)) // spare symbol
	case 1:
		return encode("nibi", append(groups(addr), byte(r.Intn(32))))
	case 2:
		return encode("nibi", append(groups(addr), byte(r.Intn(32)), byte(r.Intn(32))))
	case 3, 4:
		// Some lengths have no padding, so drop bytes until there is some.
		for len(addr)%5 == 0 && len(addr) > 0 {
			addr = addr[:len(addr)-1]
		}
		g := groups(addr)
		if len(g) > 0 {
			g[len(g)-1] |= 1
		}
		return encode("nibi", g)
	case 5:
		return "N" + good[1:]
	case 6:
		return strings.ToUpper(good)
	case 7:
		return encode([]string{"cosmos", "nibivaloper", "nib", "nibi1"}[r.Intn(4)], groups(addr))
	case 8:
		return []string{"", " ", "nibi1", "1", encode("nibi", nil)}[r.Intn(5)]
	case 9:
		return encode("nibi", groups(make([]byte, 254+r.Intn(4))))
	case 10:
		return encode("nibi", make([]byte, 1010+r.Intn(6)))
	case 11:
		return []string{" " + good, good + " "}[r.Intn(2)]
	case 12:
		b := []byte(good)
		b[r.Intn(len(b))] = "qp1bQ~"[r.Intn(6)]
		return string(b)
	default:
		return good[:len(good)-1]
	}
}
