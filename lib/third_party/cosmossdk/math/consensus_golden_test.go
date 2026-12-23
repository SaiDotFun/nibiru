package math_test

import (
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"strings"
	"testing"

	"github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
)

// update rewrites testdata/consensus_golden.txt from the current code.
var update = flag.Bool("update", false, "rewrite golden files")

// try runs f and returns its result, or the panic message if it panics.
func try(f func() string) (out string) {
	defer func() {
		if r := recover(); r != nil {
			out = fmt.Sprintf("panic(%v)", r)
		}
	}()
	return f()
}

func decHex(d math.LegacyDec) string {
	bz, err := d.Marshal()
	if err != nil {
		return "err(" + err.Error() + ")"
	}
	return hex.EncodeToString(bz)
}

// decOperands covers signs, half-way rounding points, the smallest unit, and
// values near the 256-bit bound.
var decOperands = []string{
	"0",
	"0.000000000000000001",
	"-0.000000000000000001",
	"0.000000000000000005",
	"0.5",
	"1",
	"-1",
	"1.5",
	"2.5",
	"-2.5",
	"3",
	"7",
	"0.333333333333333333",
	"0.666666666666666667",
	"123456789.123456789123456789",
	"1000000000000000000000000000000",
}

// decStrings exercises parsing, including rejected inputs.
var decStrings = []string{
	"", "0", "-0", "1", "+1", "01", ".5", "5.", "0.5", "-0.5", "1e3", "1,0",
	"1.0000000000000000001", "0.123456789012345678",
	"123456789012345678901234567890123456789012345678901234567.0",
	"115792089237316195423570985008687907853269984665640564039457.584007913129639935",
	"115792089237316195423570985008687907853269984665640564039457.584007913129639936",
	"abc", "1.2.3", " 1",
}

var intStrings = []string{
	"0", "-0", "1", "-1", "18446744073709551615", "18446744073709551616",
	"9223372036854775807", "9223372036854775808", "-9223372036854775809",
	"115792089237316195423570985008687907853269984665640564039457584007913129639935",
	"115792089237316195423570985008687907853269984665640564039457584007913129639936",
	"-115792089237316195423570985008687907853269984665640564039457584007913129639935",
	"0x10", "abc",
}

func goldenLines() []string {
	var out []string
	add := func(format string, args ...any) {
		out = append(out, fmt.Sprintf(format, args...))
	}

	for _, s := range decStrings {
		add("LegacyNewDecFromStr(%q) = %s", s, try(func() string {
			d, err := math.LegacyNewDecFromStr(s)
			if err != nil {
				return "err(" + err.Error() + ")"
			}
			return d.String() + " " + decHex(d)
		}))
	}

	decs := make([]math.LegacyDec, len(decOperands))
	for i, s := range decOperands {
		decs[i] = math.LegacyMustNewDecFromStr(s)
	}

	for i, a := range decs {
		sa := decOperands[i]
		unary := []struct {
			name string
			f    func() string
		}{
			{"String", func() string { return a.String() }},
			{"Marshal", func() string { return decHex(a) }},
			{"Size", func() string { return fmt.Sprint(a.Size()) }},
			{"MarshalTo", func() string {
				buf := make([]byte, a.Size())
				n, err := a.MarshalTo(buf)
				return fmt.Sprintf("%d %s %v", n, hex.EncodeToString(buf), err)
			}},
			{"MarshalJSON", func() string {
				bz, err := json.Marshal(a)
				return fmt.Sprintf("%s %v", bz, err)
			}},
			{"MarshalAmino", func() string {
				bz, err := a.MarshalAmino()
				return fmt.Sprintf("%x %v", bz, err)
			}},
			{"SortableDecBytes", func() string {
				return string(math.LegacySortableDecBytes(a))
			}},
			{"ValidSortableDec", func() string {
				return fmt.Sprint(math.LegacyValidSortableDec(a))
			}},
			{"Neg", func() string { return a.Neg().String() }},
			{"Abs", func() string { return a.Abs().String() }},
			{"Ceil", func() string { return a.Ceil().String() }},
			{"RoundInt", func() string { return a.RoundInt().String() }},
			{"RoundInt64", func() string { return fmt.Sprint(a.RoundInt64()) }},
			{"TruncateInt", func() string { return a.TruncateInt().String() }},
			{"TruncateInt64", func() string {
				return fmt.Sprint(a.TruncateInt64())
			}},
			{"BigInt", func() string { return a.BigInt().String() }},
			{"Power(0)", func() string { return a.Power(0).String() }},
			{"Power(2)", func() string { return a.Power(2).String() }},
			{"Power(3)", func() string { return a.Power(3).String() }},
			{"Power(7)", func() string { return a.Power(7).String() }},
			{"MulInt64(-3)", func() string { return a.MulInt64(-3).String() }},
			{"MulInt(7)", func() string {
				return a.MulInt(math.NewInt(7)).String()
			}},
			{"QuoInt64(3)", func() string { return a.QuoInt64(3).String() }},
			{"QuoInt64(-7)", func() string { return a.QuoInt64(-7).String() }},
			{"QuoInt(0)", func() string {
				return a.QuoInt(math.ZeroInt()).String()
			}},
			{"QuoInt(6)", func() string {
				return a.QuoInt(math.NewInt(6)).String()
			}},
		}
		for _, u := range unary {
			add("%s.%s = %s", sa, u.name, try(u.f))
		}

		for j, b := range decs {
			sb := decOperands[j]
			binary := []struct {
				name string
				f    func() string
			}{
				{"Add", func() string { return a.Add(b).String() }},
				{"Sub", func() string { return a.Sub(b).String() }},
				{"Mul", func() string { return a.Mul(b).String() }},
				{"MulTruncate", func() string { return a.MulTruncate(b).String() }},
				{"Quo", func() string { return a.Quo(b).String() }},
				{"QuoTruncate", func() string { return a.QuoTruncate(b).String() }},
				{"QuoRoundUp", func() string { return a.QuoRoundUp(b).String() }},
				{"Cmp", func() string {
					return fmt.Sprint(a.Equal(b), a.GT(b), a.LT(b), a.LTE(b))
				}},
				{"Min", func() string { return math.LegacyMinDec(a, b).String() }},
				{"Max", func() string { return math.LegacyMaxDec(a, b).String() }},
			}
			for _, op := range binary {
				add("%s.%s(%s) = %s", sa, op.name, sb, try(op.f))
			}
		}
	}

	for _, s := range []string{
		`"1.5"`, `"-0.000000000000000001"`, `"1.0000000000000000001"`, `1.5`,
		`null`, `""`, `"abc"`,
	} {
		add("LegacyDec.UnmarshalJSON(%s) = %s", s, try(func() string {
			var d math.LegacyDec
			err := json.Unmarshal([]byte(s), &d)
			if err != nil {
				return "err(" + err.Error() + ")"
			}
			if d.IsNil() {
				return "nil"
			}
			return d.String()
		}))
	}
	for _, s := range []string{
		"", "1500000000000000000", "-1", "abc",
		strings.Repeat("9", 100),
	} {
		add("LegacyDec.Unmarshal(%q) = %s", s, try(func() string {
			var d math.LegacyDec
			if err := d.Unmarshal([]byte(s)); err != nil {
				return "err(" + err.Error() + ")"
			}
			if d.IsNil() {
				return "nil"
			}
			return d.String()
		}))
	}
	add("LegacyDec{}.Marshal = %s", try(func() string {
		return decHex(math.LegacyDec{})
	}))
	add("LegacyDec{}.MarshalJSON = %s", try(func() string {
		bz, err := json.Marshal(math.LegacyDec{})
		return fmt.Sprintf("%s %v", bz, err)
	}))
	add("LegacyNewDecWithPrec(12345, 3) = %s", try(func() string {
		return math.LegacyNewDecWithPrec(12345, 3).String()
	}))
	add("LegacyNewDecFromIntWithPrec(-12345, 20) = %s", try(func() string {
		return math.LegacyNewDecFromIntWithPrec(math.NewInt(-12345), 20).String()
	}))
	add("LegacyNewDecFromBigIntWithPrec(7, 18) = %s", try(func() string {
		return math.LegacyNewDecFromBigIntWithPrec(big.NewInt(7), 18).String()
	}))

	for _, s := range intStrings {
		add("NewIntFromString(%q) = %s", s, try(func() string {
			i, ok := math.NewIntFromString(s)
			if !ok {
				return "false"
			}
			bz, err := i.Marshal()
			buf := make([]byte, i.Size())
			n, err2 := i.MarshalTo(buf)
			js, err3 := json.Marshal(i)
			return fmt.Sprintf("%s %x %v %d %x %v %s %v",
				i, bz, err, n, buf, err2, js, err3)
		}))
		add("Int.Unmarshal(%q) = %s", s, try(func() string {
			var i math.Int
			if err := i.Unmarshal([]byte(s)); err != nil {
				return "err(" + err.Error() + ")"
			}
			return i.String()
		}))
		add("Int.UnmarshalJSON(%q) = %s", s, try(func() string {
			var i math.Int
			if err := json.Unmarshal([]byte(`"`+s+`"`), &i); err != nil {
				return "err(" + err.Error() + ")"
			}
			return i.String()
		}))
	}

	max := math.NewIntFromBigInt(new(big.Int).Sub(
		new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)))
	ints := []math.Int{
		math.ZeroInt(), math.OneInt(), math.NewInt(-7), math.NewInt(7),
		math.NewInt(2), max, max.Neg(),
	}
	for _, a := range ints {
		for _, b := range ints {
			for _, op := range []struct {
				name string
				f    func() string
			}{
				{"Add", func() string { return a.Add(b).String() }},
				{"Sub", func() string { return a.Sub(b).String() }},
				{"Mul", func() string { return a.Mul(b).String() }},
				{"Quo", func() string { return a.Quo(b).String() }},
				{"Mod", func() string { return a.Mod(b).String() }},
				{"Min", func() string { return math.MinInt(a, b).String() }},
				{"Max", func() string { return math.MaxInt(a, b).String() }},
			} {
				add("Int(%s).%s(%s) = %s", a, op.name, b, try(op.f))
			}
		}
	}
	add("Int{}.Marshal = %s", try(func() string {
		bz, err := math.Int{}.Marshal()
		return fmt.Sprintf("%x %v", bz, err)
	}))
	add("Int{}.MarshalJSON = %s", try(func() string {
		bz, err := json.Marshal(math.Int{})
		return fmt.Sprintf("%s %v", bz, err)
	}))
	add("NewIntWithDecimal(3, 18) = %s", try(func() string {
		return math.NewIntWithDecimal(3, 18).String()
	}))
	add("NewIntWithDecimal(1, 78) = %s", try(func() string {
		return math.NewIntWithDecimal(1, 78).String()
	}))
	add("NewIntFromUint64(max) = %s", try(func() string {
		return math.NewIntFromUint64(^uint64(0)).String()
	}))
	add("NewIntFromBigInt(2^256) = %s", try(func() string {
		return math.NewIntFromBigInt(new(big.Int).Lsh(big.NewInt(1), 256)).String()
	}))

	for _, n := range []uint64{0, 1, ^uint64(0)} {
		add("Uint(%d) = %s", n, try(func() string {
			u := math.NewUint(n)
			bz, err := u.Marshal()
			buf := make([]byte, u.Size())
			m, err2 := u.MarshalTo(buf)
			js, err3 := json.Marshal(u)
			var back math.Uint
			err4 := back.Unmarshal(bz)
			return fmt.Sprintf("%s %x %v %d %x %v %s %v %s %v",
				u, bz, err, m, buf, err2, js, err3, back, err4)
		}))
	}
	for _, s := range []string{"-1", "abc", intStrings[10]} {
		add("Uint.Unmarshal(%q) = %s", s, try(func() string {
			var u math.Uint
			if err := u.Unmarshal([]byte(s)); err != nil {
				return "err(" + err.Error() + ")"
			}
			return u.String()
		}))
	}
	return out
}

// TestConsensusGolden pins rounding, parsing and encoding results that state
// and signatures depend on. The golden file was produced by the upstream
// cosmossdk.io/math v1.5.3 source before any code was removed.
func TestConsensusGolden(t *testing.T) {
	const path = "testdata/consensus_golden.txt"
	got := strings.Join(goldenLines(), "\n") + "\n"
	if *update {
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	gotLines := strings.Split(got, "\n")
	wantLines := strings.Split(string(want), "\n")
	for i := 0; i < len(gotLines) && i < len(wantLines); i++ {
		if gotLines[i] != wantLines[i] {
			t.Fatalf("line %d:\n got: %s\nwant: %s", i+1, gotLines[i], wantLines[i])
		}
	}
	if len(gotLines) != len(wantLines) {
		t.Fatalf("got %d lines, want %d", len(gotLines), len(wantLines))
	}
}
