package mapping

import (
	"encoding/binary"
	"encoding/json"
	"fmt"
	"time"

	sdkmath "cosmossdk.io/math"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// Sink receives each contract storage record as soon as it is produced. The
// key is local to the contract, as cw-storage-plus writes it.
type Sink func(key, value []byte) error

// ItemKey is the storage key of a cw-storage-plus Item.
func ItemKey(name string) []byte { return []byte(name) }

// MapKey is the storage key of a cw-storage-plus Map entry: the namespace and
// every key part but the last carry a two-byte big-endian length prefix.
func MapKey(namespace string, parts ...[]byte) []byte {
	if len(parts) == 0 {
		panic("mapping: MapKey needs at least one key part")
	}
	out := lengthPrefixed(nil, []byte(namespace))
	for _, part := range parts[:len(parts)-1] {
		out = lengthPrefixed(out, part)
	}
	return append(out, parts[len(parts)-1]...)
}

func lengthPrefixed(out, part []byte) []byte {
	if len(part) > 0xffff {
		panic("mapping: key part longer than 65535 bytes")
	}
	out = binary.BigEndian.AppendUint16(out, uint16(len(part)))
	return append(out, part...)
}

// U64Key encodes a u64 key part the way cw-storage-plus does: big-endian.
func U64Key(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }

// emit encodes value as JSON and passes it to the sink.
func emit(out Sink, key []byte, value any) error {
	bz, err := json.Marshal(value)
	if err != nil {
		return fmt.Errorf("encode %q: %w", key, err)
	}
	return out(key, bz)
}

// Coin is a cosmwasm Coin: the amount is a decimal string.
type Coin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

// DecCoin is a coin with an 18-decimal amount, written as a decimal string.
type DecCoin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

func coinsJSON(coins sdk.Coins) []Coin {
	out := make([]Coin, 0, len(coins))
	for _, c := range coins {
		out = append(out, Coin{Denom: c.Denom, Amount: c.Amount.String()})
	}
	return out
}

func decCoinsJSON(coins sdk.DecCoins) []DecCoin {
	out := make([]DecCoin, 0, len(coins))
	for _, c := range coins {
		out = append(out, DecCoin{Denom: c.Denom, Amount: decString(c.Amount)})
	}
	return out
}

// decString writes a Dec without trailing zeros, as cosmwasm Decimal256
// serializes: "1.5", "2", "0".
func decString(d sdkmath.LegacyDec) string {
	s := d.String()
	for len(s) > 0 && s[len(s)-1] == '0' {
		s = s[:len(s)-1]
	}
	if len(s) > 0 && s[len(s)-1] == '.' {
		s = s[:len(s)-1]
	}
	if s == "" || s == "-" {
		return "0"
	}
	return s
}

// nanos writes a time as cosmwasm Timestamp does: nanoseconds since the Unix
// epoch as a decimal string. Times before the epoch are rejected.
func nanos(t time.Time) (string, error) {
	n := t.UnixNano()
	if n < 0 || t.Year() > 2262 {
		return "", fmt.Errorf("time %s outside the Timestamp range", t)
	}
	return fmt.Sprint(n), nil
}

func mustNanos(t time.Time) string {
	s, err := nanos(t)
	if err != nil {
		panic(err)
	}
	return s
}

// lpSplit reads one address with a one-byte length prefix from the front of
// key, as the SDK's address.MustLengthPrefix writes it.
func lpSplit(key []byte) (addr, rest []byte, err error) {
	if len(key) < 1 || len(key) < 1+int(key[0]) || key[0] == 0 {
		return nil, nil, fmt.Errorf("bad length-prefixed address in %x", key)
	}
	n := int(key[0])
	return key[1 : 1+n], key[1+n:], nil
}

// cstrSplit reads one null-terminated string, as x/collections writes them.
func cstrSplit(key []byte) (s string, rest []byte, err error) {
	for i, c := range key {
		if c == 0 {
			return string(key[:i]), key[i+1:], nil
		}
	}
	return "", nil, fmt.Errorf("string key %x is not null terminated", key)
}

func be64(key []byte) (uint64, []byte, error) {
	if len(key) < 8 {
		return 0, nil, fmt.Errorf("key %x shorter than 8 bytes", key)
	}
	return binary.BigEndian.Uint64(key), key[8:], nil
}

func noRest(rest []byte) error {
	if len(rest) != 0 {
		return fmt.Errorf("unexpected trailing key bytes %x", rest)
	}
	return nil
}
