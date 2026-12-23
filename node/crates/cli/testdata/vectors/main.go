// Command vectors writes what the Go client's output cannot show: key records
// of versions before Cosmos SDK 0.46, and the YAML of difficult JSON. From the
// repo root:
//
//	go run ./node/crates/cli/testdata/vectors > node/crates/cli/testdata/vectors.json
package main

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"strings"

	"sigs.k8s.io/yaml"

	"github.com/NibiruChain/nibiru/v2/eth/crypto/ethsecp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	cryptocodec "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/hd"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/multisig"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
)

// The fields and names of the unexported types in crypto/keyring.
type info interface{ isInfo() }

type localInfo struct {
	Name         string             `json:"name"`
	PubKey       cryptotypes.PubKey `json:"pubkey"`
	PrivKeyArmor string             `json:"privkey.armor"`
	Algo         hd.PubKeyType      `json:"algo"`
}

type ledgerInfo struct {
	Name   string             `json:"name"`
	PubKey cryptotypes.PubKey `json:"pubkey"`
	Path   hd.BIP44Params     `json:"path"`
	Algo   hd.PubKeyType      `json:"algo"`
}

type offlineInfo struct {
	Name   string             `json:"name"`
	PubKey cryptotypes.PubKey `json:"pubkey"`
	Algo   hd.PubKeyType      `json:"algo"`
}

type multisigPubKeyInfo struct {
	PubKey cryptotypes.PubKey `json:"pubkey"`
	Weight uint               `json:"weight"`
}

type multiInfo struct {
	Name      string               `json:"name"`
	PubKey    cryptotypes.PubKey   `json:"pubkey"`
	Threshold uint                 `json:"threshold"`
	PubKeys   []multisigPubKeyInfo `json:"pubkeys"`
}

func (localInfo) isInfo()   {}
func (ledgerInfo) isInfo()  {}
func (offlineInfo) isInfo() {}
func (multiInfo) isInfo()   {}

type record struct {
	Kind    string `json:"kind"`
	Bytes   string `json:"bytes"`
	Address string `json:"address"`
	Private string `json:"private,omitempty"`
}

type text struct {
	JSON string `json:"json"`
	YAML string `json:"yaml"`
}

func records() (out []record) {
	cdc := codec.NewLegacyAmino()
	cryptocodec.RegisterCrypto(cdc)
	cdc.RegisterConcrete(&ethsecp256k1.PubKey{}, ethsecp256k1.PubKeyName, nil)
	cdc.RegisterConcrete(&ethsecp256k1.PrivKey{}, ethsecp256k1.PrivKeyName, nil)
	cdc.RegisterInterface((*info)(nil), nil)
	cdc.RegisterConcrete(localInfo{}, "crypto/keys/localInfo", nil)
	cdc.RegisterConcrete(ledgerInfo{}, "crypto/keys/ledgerInfo", nil)
	cdc.RegisterConcrete(offlineInfo{}, "crypto/keys/offlineInfo", nil)
	cdc.RegisterConcrete(multiInfo{}, "crypto/keys/multiInfo", nil)

	add := func(kind string, i info, key cryptotypes.PubKey, private []byte) {
		out = append(out, record{
			Kind:    kind,
			Bytes:   hex.EncodeToString(cdc.MustMarshalLengthPrefixed(i)),
			Address: hex.EncodeToString(key.Address()),
			Private: hex.EncodeToString(private),
		})
	}
	seed := sha256.Sum256([]byte("a throwaway key"))
	plain := &secp256k1.PrivKey{Key: seed[:]}
	ether := &ethsecp256k1.PrivKey{Key: seed[:]}
	key := plain.PubKey()
	algo := hd.Secp256k1Type
	add("local", localInfo{"old", key, string(cdc.MustMarshal(plain)), algo}, key, seed[:])
	add("local", localInfo{"old", ether.PubKey(), string(cdc.MustMarshal(ether)), "eth_secp256k1"},
		ether.PubKey(), seed[:])
	add("ledger", ledgerInfo{"old", key, *hd.NewFundraiserParams(1, 118, 2), algo}, key, nil)
	add("offline", offlineInfo{"old", key, algo}, key, nil)
	both := multisig.NewLegacyAminoPubKey(1, []cryptotypes.PubKey{key, ether.PubKey()})
	add("multi", multiInfo{"old", both, 1, []multisigPubKeyInfo{{key, 1}, {ether.PubKey(), 1}}}, both, nil)
	return out
}

func texts() (out []text) {
	long := strings.Repeat("some words that go on ", 9)
	values := []any{
		"", " ", "a", "true", "yes", "No", "on", "null", "~", "1", "-1", "1.5", "1e3", "0x1f", "0o7",
		"1_000", ".5", ".inf", "2026-01-02", "2026-01-02T03:04:05Z", "12:30", "a: b", "a:b", "a #b",
		"a#b", "- a", "-", "-a", "?", "? a", "!x", "&x", "*x", "%x", "@x", "`x", "'x'", `"x"`, "{a}",
		"[a]", "a,b", "a\nb", "a\n", "\na", "a\tb", " a", "a ", "é", "日本", "\u0000", "\u0085", "\u2028",
		"\ufeff", "😀", "<a&b>", "=", "<<", "a\\b", "a'b: c", long, long + "\n" + long,
		strings.Repeat("x", 200), strings.Repeat("AbC1", 40) + "==", "nibi1" + strings.Repeat("q", 90),
		0, 1.5, 12345678901, true, nil,
	}
	for _, v := range values {
		for _, v := range []any{v, map[string]any{"key": v, "a10": v, "a9": []any{v, v}}} {
			bz, err := json.Marshal(v)
			if err != nil {
				panic(err)
			}
			out = append(out, toText(string(bz)))
		}
	}
	for _, s := range []string{
		`{}`, `[]`, `{"a":{},"b":[]}`, `[[1,2],[],[[3]]]`, `[{"a":1,"b":2},{"c":[{"d":null}]}]`,
		`{"true":1,"1":2,"":3,"a b":4,"a: b":5,"A":6,"a":7,"_":8,"a2":9,"a10":10,"a1b":11}`,
		`{"a":{"b":{"c":"` + long + `"}}}`,
	} {
		out = append(out, toText(s))
	}
	return out
}

func toText(s string) text {
	bz, err := yaml.JSONToYAML([]byte(s))
	if err != nil {
		panic(err)
	}
	return text{s, string(bz)}
}

func main() {
	enc := json.NewEncoder(os.Stdout)
	enc.SetIndent("", " ")
	if err := enc.Encode(map[string]any{"records": records(), "yaml": texts()}); err != nil {
		panic(err)
	}
}
