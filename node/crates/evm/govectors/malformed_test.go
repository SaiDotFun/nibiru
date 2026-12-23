package govectors

import (
	"slices"
	"strings"

	"github.com/cosmos/btcutil/bech32"
	gethcommon "github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/vm"
	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// oddBytes are texts that Go strings can hold and that print in special ways.
var oddBytes = []string{
	"", " ", "\x00", "a\x00b", "\xff", "a\xffb", "\xf0\x9f\x92", "\xed\xa0\x80",
	"\a\b\f\n\r\t\v\x1b\x7f", `"'\`, "é\u200b\u00a0\u0301\U0001f600\U0010ffff\ufffd", "<&>",
}

// malformedAddresses are texts that are almost addresses, for a and its bech32.
func malformedAddresses(r *runner, a gethcommon.Address) []string {
	digits := strings.ToLower(a.Hex()[2:])
	good := sdk.AccAddress(a.Bytes()).String()
	// symbols is a payload with a valid checksum, however the bits fall.
	symbols := func(prefix string, n int, last byte) string {
		data := make([]byte, n)
		if n > 0 {
			data[n-1] = last
		}
		text, err := bech32.Encode(prefix, data)
		require.NoError(r.t, err)
		return text
	}
	return append(slices.Clone(oddBytes),
		digits, "0X"+digits, strings.ToUpper(good),
		"0x0x"+digits, "0x", "0x"+digits[1:], "0x"+digits+"0", "0x"+digits[1:]+"g",
		"0x"+digits[2:]+"\xff\xff", " "+good, good+"\x00", good[:len(good)-1], good+"q", strings.ToUpper(good[:9])+good[9:],
		symbols("nibi", 32, 0), // 20 bytes
		symbols("nibi", 33, 0), // a spare symbol
		symbols("nibi", 34, 0), // 21 bytes
		symbols("nibi", 52, 0), // 32 bytes
		symbols("nibi", 52, 1), // padding bits set
		symbols("nibi", 53, 0),
		symbols("nibi", 0, 0), symbols("nibi", 1, 0),
		symbols("nibi", 408, 0), symbols("nibi", 410, 0), // 255 and 256 bytes
		symbols("cosmos", 32, 0), symbols("cosmos", 33, 0), symbols(`"\`, 32, 0),
	)
}

func malformedDenoms() []string {
	return append(slices.Clone(oddBytes),
		"ucoin\x00", "ucoin\xff", "UCOIN", " ucoin", "tf", "tf/", "tf//", "tf/a", "tf/a/", "tf/a/b", "tf/a/b/c",
		"tf/a/\x00", "tf/a/\xff", "tf/\x00/b", "tf//b", `tf/"/'`, "TF/a/b", "uc", strings.Repeat("a", 129),
	)
}

// answers is code that returns data, or reverts with it.
func answers(end vm.OpCode, data []byte) []byte {
	n := byte(len(data))
	return append([]byte{
		byte(vm.PUSH1), n, byte(vm.PUSH1), 12, byte(vm.PUSH1), 0, byte(vm.CODECOPY),
		byte(vm.PUSH1), n, byte(vm.PUSH1), 0, byte(end),
	}, data...)
}
