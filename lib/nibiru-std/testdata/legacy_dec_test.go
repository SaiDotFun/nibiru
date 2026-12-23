// Package testdata records LegacyDec results from cosmossdk.io/math for the
// Rust port in src/legacy_dec.rs.
//
//	go test ./lib/nibiru-std/testdata          # check legacy_dec.json
//	go test ./lib/nibiru-std/testdata -update  # rewrite it
package testdata

import (
	"bytes"
	"encoding/json"
	"flag"
	"math/big"
	"math/rand"
	"os"
	"testing"

	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/stretchr/testify/require"
)

var update = flag.Bool("update", false, "rewrite legacy_dec.json")

// result is the text of a value, or null when Go panics.
func result(op func() string) (out *string) {
	defer func() {
		if recover() != nil {
			out = nil
		}
	}()
	text := op()
	return &text
}

func TestLegacyDecVectors(t *testing.T) {
	rng := rand.New(rand.NewSource(1))
	random := func(bits int, signed bool) *big.Int {
		n := new(big.Int).Rand(rng, new(big.Int).Lsh(big.NewInt(1), uint(1+rng.Intn(bits))))
		if signed && rng.Intn(4) == 0 {
			n.Neg(n)
		}
		return n
	}
	dec := func(n *big.Int) math.LegacyDec { return math.LegacyNewDecFromBigIntWithPrec(n, 18) }
	half := big.NewInt(500_000_000_000_000_000)
	one := big.NewInt(1_000_000_000_000_000_000)
	type pair struct {
		a, b *big.Int
	}
	limit := new(big.Int).Sub(new(big.Int).Mul(new(big.Int).Lsh(big.NewInt(1), 256), one), big.NewInt(1))
	pairs := []pair{
		{big.NewInt(0), big.NewInt(0)}, {one, big.NewInt(0)}, {limit, limit}, {limit, one},
		{new(big.Int).Neg(limit), big.NewInt(1)}, {limit, big.NewInt(1)},
		// Ties round to even.
		{big.NewInt(1), half}, {big.NewInt(3), half}, {big.NewInt(-1), half}, {big.NewInt(-3), half},
		{half, one}, {big.NewInt(1_500_000_000_000_000_000), one}, {big.NewInt(2_500_000_000_000_000_000), one},
		{big.NewInt(1), big.NewInt(2_000_000_000_000_000_000)}, {big.NewInt(-1), big.NewInt(2_000_000_000_000_000_000)},
	}
	for range 200 {
		pairs = append(pairs, pair{random(200, true), random(200, true)})
	}
	type vector struct {
		A       string             `json:"a"`
		B       string             `json:"b"`
		N       string             `json:"n"`
		Text    string             `json:"text"`
		Results map[string]*string `json:"results"`
	}
	vectors := []vector{}
	for _, p := range pairs {
		a, b := dec(p.a), dec(p.b)
		n := math.NewIntFromBigInt(random(100, false))
		text := func(op func() math.LegacyDec) *string {
			return result(func() string { return op().String() })
		}
		whole := func(op func() math.Int) *string {
			return result(func() string {
				i := op()
				if i.IsNegative() {
					panic("the Rust type is unsigned")
				}
				return i.String()
			})
		}
		vectors = append(vectors, vector{p.a.String(), p.b.String(), n.String(), a.String(), map[string]*string{
			"add":          text(func() math.LegacyDec { return a.Add(b) }),
			"sub":          text(func() math.LegacyDec { return a.Sub(b) }),
			"mul":          text(func() math.LegacyDec { return a.Mul(b) }),
			"mul_truncate": text(func() math.LegacyDec { return a.MulTruncate(b) }),
			"quo":          text(func() math.LegacyDec { return a.Quo(b) }),
			"quo_truncate": text(func() math.LegacyDec { return a.QuoTruncate(b) }),
			"quo_round_up": text(func() math.LegacyDec { return a.QuoRoundUp(b) }),
			"mul_int":      text(func() math.LegacyDec { return a.MulInt(n) }),
			"quo_int":      text(func() math.LegacyDec { return a.QuoInt(n) }),
			"truncate_int": whole(a.TruncateInt),
			"round_int":    whole(a.RoundInt),
		}})
	}
	got, err := json.Marshal(vectors)
	require.NoError(t, err)
	got = append(bytes.ReplaceAll(got, []byte("},{"), []byte("},\n{")), '\n')
	if *update {
		require.NoError(t, os.WriteFile("legacy_dec.json", got, 0o644))
	}
	want, err := os.ReadFile("legacy_dec.json")
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got), "vectors differ; rerun with -update")
}
