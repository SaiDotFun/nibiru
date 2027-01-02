package main

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"encoding/hex"
	"fmt"
	"math/big"
	"math/rand"
	"reflect"
	"strings"
	"time"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/gogoproto/proto"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"

	nibiruapp "github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/eth/crypto/ethsecp256k1"
	"github.com/NibiruChain/nibiru/v2/evm"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/multisig"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256r1"
	cryptotypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/signing"
	authsigning "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/signing"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Vector records what Go does with one transaction. Each result is a value or
// "codespace/code" of the error, with panics as Go's runTx reports them.
type Vector struct {
	Name    string `json:"name"`
	Tx      string `json:"tx"`
	Types   string `json:"types,omitempty"`  // message types, for real transactions
	Decode  string `json:"decode,omitempty"` // set only on failure
	Basic   string `json:"basic,omitempty"`
	Signers string `json:"signers,omitempty"`
	Payer   string `json:"payer,omitempty"`
	Sigs    string `json:"sigs,omitempty"`
	Direct  string `json:"direct,omitempty"`
	Aux     string `json:"aux,omitempty"`
	Amino   string `json:"amino,omitempty"`
}

// EthVector records validation, hash and sender of one Ethereum message.
type EthVector struct {
	Name    string `json:"name"`
	Msg     string `json:"msg"`
	Default string `json:"default"`
	ZeroGas string `json:"zero_gas"`
	Hash    string `json:"hash,omitempty"`
	Sender  string `json:"sender,omitempty"`
}

type gen struct {
	rng    *rand.Rand
	cfg    nibiruapp.EncodingConfig
	schema *Schema
	text   bool // keep sign bytes instead of their hash
	chain  int64

	damaged map[string]int // how often reads did each kind of damage
}

// attempt runs fn and turns an error or panic into its ABCI code.
func attempt(fn func() (string, error)) (out string) {
	defer func() {
		if recover() != nil {
			out = "undefined/111222"
		}
	}()
	s, err := fn()
	if err != nil {
		space, code, _ := sdkioerrors.ABCIInfo(err, false)
		return fmt.Sprintf("%s/%d", space, code)
	}
	return s
}

func (g *gen) digest(b []byte) string {
	if g.text {
		return string(b)
	}
	return hex.EncodeToString(crypto.Keccak256(b)[:8])
}

const (
	testChain    = "nibiru-<test>-1"
	testAccount  = 7
	testSequence = 9
)

// signerKey is the first signer's key, or a fixed one when it has none.
func signerKey(tx sdk.Tx) cryptotypes.PubKey {
	infos := tx.(interface{ GetProtoTx() *txtypes.Tx }).GetProtoTx().AuthInfo.SignerInfos
	if len(infos) > 0 && infos[0].PublicKey != nil {
		if key, ok := infos[0].PublicKey.GetCachedValue().(cryptotypes.PubKey); ok {
			return key
		}
	}
	return &secp256k1.PubKey{Key: append([]byte{2}, make([]byte, 32)...)}
}

func (g *gen) run(name string, bz []byte) Vector {
	v := Vector{Name: name, Tx: hex.EncodeToString(bz)}
	tx, err := g.cfg.TxConfig.TxDecoder()(bz)
	if err != nil {
		v.Decode = attempt(func() (string, error) { return "", err })
		return v
	}
	full := tx.(authsigning.Tx)
	address := sdk.AccAddress(make([]byte, 20)).String()
	v.Basic = attempt(func() (string, error) { return "ok", tx.ValidateBasic() })
	v.Signers = attempt(func() (string, error) {
		out := []string{}
		for _, s := range full.GetSigners() {
			out = append(out, hex.EncodeToString(s))
		}
		if len(out) > 0 && out[0] != "" {
			address = sdk.AccAddress(full.GetSigners()[0]).String()
		}
		return "[" + strings.Join(out, ",") + "]", nil
	})
	v.Payer = attempt(func() (string, error) { return "0x" + hex.EncodeToString(full.FeePayer()), nil })
	v.Sigs = attempt(func() (string, error) {
		sigs, err := full.GetSignaturesV2()
		out := []string{}
		for _, s := range sigs {
			out = append(out, fmt.Sprintf("%s %s %d", keyText(s.PubKey), sigText(s.Data), s.Sequence))
		}
		return g.digest([]byte(strings.Join(out, "\n"))), err
	})
	account, sequence := uint64(testAccount), uint64(testSequence)
	if len(bz)%4 == 0 { // the sign document leaves out zeros
		account, sequence = 0, 0
	}
	sign := func(mode signing.SignMode) string {
		return attempt(func() (string, error) {
			bz, err := g.cfg.TxConfig.SignModeHandler().GetSignBytes(mode, authsigning.SignerData{
				Address: address, ChainID: testChain, AccountNumber: account,
				Sequence: sequence, PubKey: signerKey(tx),
			}, tx)
			if err != nil {
				return "", err
			}
			if g.text && mode != signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON {
				return hex.EncodeToString(bz), nil
			}
			return g.digest(bz), nil
		})
	}
	v.Direct = sign(signing.SignMode_SIGN_MODE_DIRECT)
	v.Aux = sign(signing.SignMode_SIGN_MODE_DIRECT_AUX)
	v.Amino = sign(signing.SignMode_SIGN_MODE_LEGACY_AMINO_JSON)
	return v
}

func keyText(k cryptotypes.PubKey) string {
	switch k := k.(type) {
	case nil:
		return "none"
	case *multisig.LegacyAminoPubKey:
		parts := []string{}
		for _, sub := range k.GetPubKeys() {
			parts = append(parts, keyText(sub))
		}
		return fmt.Sprintf("multi%d(%s)", k.Threshold, strings.Join(parts, ","))
	case *secp256k1.PubKey, *secp256r1.PubKey, *ed25519.PubKey, *ethsecp256k1.PubKey:
		return proto.MessageName(k) + ":" + hex.EncodeToString(k.Bytes())
	default:
		return proto.MessageName(k)
	}
}

func sigText(d signing.SignatureData) string {
	switch d := d.(type) {
	case nil:
		return "none"
	case *signing.SingleSignatureData:
		return fmt.Sprintf("single%d:%x", d.SignMode, d.Signature)
	case *signing.MultiSignatureData:
		parts := []string{}
		for _, s := range d.Signatures {
			if s == nil { // a signature without a mode
				s = &signing.SingleSignatureData{}
			}
			parts = append(parts, sigText(s))
		}
		bits, elems := uint32(0), []byte{}
		if d.BitArray != nil {
			bits, elems = d.BitArray.ExtraBitsStored, d.BitArray.Elems
		}
		return fmt.Sprintf("multi%d:%x(%s)", bits, elems, strings.Join(parts, ","))
	default:
		panic("unknown signature data")
	}
}

func pick[T any](g *gen, from ...T) T { return from[g.rng.Intn(len(from))] }

func (g *gen) bytes(max int) []byte {
	b := make([]byte, g.rng.Intn(max+1))
	g.rng.Read(b)
	return b
}

func (g *gen) string() string {
	addr := make([]byte, pick(g, 20, 20, 32))
	addr[0] = byte(g.rng.Intn(4))
	return pick(g,
		sdk.AccAddress(addr).String(), sdk.AccAddress(addr).String(),
		sdk.AccAddress(addr).String(), sdk.ValAddress(addr).String(),
		strings.ToUpper(sdk.AccAddress(addr).String()),
		"", "unibi", "a<b>&\"\\\n\u2028é", "bad\xff\xfeutf8\xe2\x82", "\x00\x1f\x7f\b\f",
	)
}

func (g *gen) int() sdkmath.Int {
	max := new(big.Int).Lsh(big.NewInt(1), 256)
	return pick(g,
		sdkmath.Int{}, sdkmath.ZeroInt(), sdkmath.NewInt(int64(g.rng.Intn(1e9))),
		sdkmath.NewInt(-5), sdkmath.NewIntFromBigInt(max.Sub(max, big.NewInt(1))),
	)
}

func (g *gen) uint64() uint64 {
	return pick(g, 0, 1, uint64(g.rng.Intn(1e6)), 1<<53+1, 1<<63, ^uint64(0))
}

// fill sets a struct to random values that proto can encode. top and path say
// where v sits, which decides the types allowed in an Any.
func (g *gen) fill(v reflect.Value, top string, path []int32, depth int) {
	switch ptr := v.Addr().Interface().(type) {
	case *sdkmath.Int:
		*ptr = g.int()
		return
	case *sdkmath.LegacyDec:
		*ptr = pick(g, sdkmath.LegacyZeroDec(), sdkmath.LegacySmallestDec(),
			sdkmath.LegacyNewDecWithPrec(-12345, 3), sdkmath.LegacyNewDec(1e15))
		return
	case *time.Time:
		*ptr = pick(g, time.Time{}, time.Unix(0, 0), time.Unix(1_700_000_000, 120_000_000),
			time.Unix(-1, 5), time.Date(2024, 2, 29, 23, 59, 59, 999_999_999, time.UTC))
		return
	case *time.Duration:
		*ptr = pick(g, 0, time.Second, -1500*time.Millisecond)
		return
	case *eth.EIP55Addr:
		g.rng.Read(ptr.Address[pick(g, 0, 20):])
		return
	case *oracletypes.Pair:
		*ptr = pick(g, oracletypes.Pair("ubtc:uusd"), oracletypes.Pair(""))
		return
	case *wasmtypes.RawContractMessage:
		*ptr = wasmtypes.RawContractMessage(pick(g,
			`{}`, `{"b":1.50,"a":[1e30,-0,9007199254740993,null]}`, `{"a":1,"a":{"z":"\ud800<"}}`,
			`not json`, `1,"x":2`, "{\"k\":\"\xff\"}", ""))
		return
	case **codectypes.Any:
		*ptr = g.any(top, path, depth)
		return
	case *secp256r1.PubKey:
		x, y := elliptic.P256().ScalarBaseMult([]byte{1, byte(g.rng.Intn(256))})
		must(ptr.Unmarshal(sized(1, elliptic.MarshalCompressed(elliptic.P256(), x, y))))
		return
	}
	switch v.Kind() {
	case reflect.Pointer:
		if depth < 6 && g.rng.Intn(3) > 0 {
			v.Set(reflect.New(v.Type().Elem()))
			g.fill(v.Elem(), top, path, depth+1)
		}
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			v.SetBytes(g.bytes(40))
			return
		}
		n := g.rng.Intn(3)
		v.Set(reflect.MakeSlice(v.Type(), n, n))
		for i := 0; i < n; i++ {
			e := v.Index(i)
			if e.Kind() == reflect.Pointer && e.Type() != anyType {
				e.Set(reflect.New(e.Type().Elem()))
				e = e.Elem()
			}
			g.fill(e, top, path, depth+1)
		}
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			field := v.Type().Field(i)
			if field.PkgPath != "" || strings.HasPrefix(field.Name, "XXX") || g.rng.Intn(6) == 0 {
				continue
			}
			n, ok := tagNumber(field.Tag.Get("protobuf"))
			if !ok {
				g.fillOneof(v, v.Field(i), top, path, depth)
				continue
			}
			g.fill(v.Field(i), top, append(path[:len(path):len(path)], n), depth+1)
		}
	case reflect.String:
		v.SetString(g.string())
	case reflect.Bool:
		v.SetBool(g.rng.Intn(2) == 0)
	case reflect.Int32:
		v.SetInt(int64(pick(g, 0, 1, 2, 3, 4, 127, -1)))
	case reflect.Int64:
		v.SetInt(int64(g.uint64()))
	case reflect.Uint32:
		v.SetUint(uint64(pick(g, 0, 1, 2, 1<<32-1)))
	case reflect.Uint64:
		v.SetUint(g.uint64())
	case reflect.Float64:
		v.SetFloat(pick(g, 0, 0, 1.5))
	default:
		panic("cannot fill " + v.Type().String())
	}
}

func (g *gen) fillOneof(parent, field reflect.Value, top string, path []int32, depth int) {
	if field.Kind() != reflect.Interface || depth > 6 {
		return
	}
	options := []reflect.Type{}
	msg := parent.Addr().Interface().(interface{ XXX_OneofWrappers() []interface{} })
	for _, w := range msg.XXX_OneofWrappers() {
		if reflect.TypeOf(w).AssignableTo(field.Type()) {
			options = append(options, reflect.TypeOf(w))
		}
	}
	w := reflect.New(pick(g, options...).Elem())
	member := w.Elem().Field(0)
	if member.Kind() == reflect.Pointer {
		member.Set(reflect.New(member.Type().Elem()))
		member = member.Elem()
	}
	g.fill(member, top, path, depth+1)
	field.Set(w)
}

// any packs a random implementation of the interface Go expects at path.
func (g *gen) any(top string, path []int32, depth int) *codectypes.Any {
	for _, a := range g.schema.Messages[top].Anys {
		if fmt.Sprint(a.Path) != fmt.Sprint(path) {
			continue
		}
		urls := g.schema.Interfaces[a.Iface]
		if len(urls) == 0 || depth > 8 {
			return nil
		}
		return g.message(strings.TrimPrefix(pick(g, urls...), "/"), depth+2)
	}
	return pick(g, nil, nil, &codectypes.Any{TypeUrl: "/cosmos.bank.v1beta1.MsgSend"})
}

func (g *gen) message(name string, depth int) *codectypes.Any {
	for {
		msg := newMessage(name)
		g.fill(reflect.ValueOf(msg).Elem(), name, nil, depth)
		if bz, ok := tryMarshal(msg); ok {
			return &codectypes.Any{TypeUrl: "/" + name, Value: bz}
		}
	}
}

// tryMarshal reports values Go cannot encode, such as a list with a nil Any.
func tryMarshal(msg proto.Message) (bz []byte, ok bool) {
	defer func() {
		if recover() != nil {
			ok = false
		}
	}()
	bz, err := proto.Marshal(msg)
	return bz, err == nil
}

func marshal(m proto.Message) []byte {
	bz, err := proto.Marshal(m)
	must(err)
	return bz
}

func (g *gen) coins() []sdk.Coin {
	out := []sdk.Coin{}
	for range g.rng.Intn(3) {
		out = append(out, sdk.Coin{Denom: g.string(), Amount: g.int()})
	}
	return out
}

// multiSignature nests other multisignatures among its parts. The number of
// parts often differs from the number of sign modes.
func (g *gen) multiSignature(depth int) []byte {
	m := &cryptotypes.MultiSignature{}
	for range g.rng.Intn(4) {
		part := g.bytes(8)
		if depth < 3 && g.rng.Intn(2) == 0 {
			part = g.multiSignature(depth + 1)
		}
		m.Signatures = append(m.Signatures, part)
	}
	return marshal(m)
}

func (g *gen) tx(msgs ...*codectypes.Any) []byte {
	body := &txtypes.TxBody{Messages: msgs, Memo: g.string(), TimeoutHeight: pick[uint64](g, 0, 0, 5)}
	if g.rng.Intn(12) == 0 {
		body.NonCriticalExtensionOptions = []*codectypes.Any{{TypeUrl: "/eth.evm.v1.ExtensionOptionsEthereumTx"}}
	}
	auth := &txtypes.AuthInfo{}
	if g.rng.Intn(3) == 0 {
		g.fill(reflect.ValueOf(auth).Elem(), "cosmos.tx.v1beta1.AuthInfo", nil, 0)
		if _, ok := tryMarshal(auth); !ok {
			auth = &txtypes.AuthInfo{}
		}
	}
	if g.rng.Intn(4) > 0 {
		auth.Fee = &txtypes.Fee{Amount: g.coins(), GasLimit: pick[uint64](g, 0, 200_000, 1<<63)}
		if g.rng.Intn(3) == 0 {
			auth.Fee.Payer = g.string()
		}
		if g.rng.Intn(3) == 0 {
			auth.Fee.Granter = g.string()
		}
	}
	raw := &txtypes.TxRaw{BodyBytes: marshal(body), AuthInfoBytes: marshal(auth)}
	for range max(g.rng.Intn(3), len(auth.SignerInfos)-g.rng.Intn(2)) {
		sig := g.bytes(65)
		if g.rng.Intn(2) == 0 {
			sig = g.multiSignature(0)
		}
		raw.Signatures = append(raw.Signatures, sig)
	}
	return marshal(raw)
}

func (g *gen) mutate(b []byte) []byte {
	b = append([]byte{}, b...)
	for range 1 + g.rng.Intn(3) {
		if len(b) == 0 {
			return b
		}
		at := g.rng.Intn(len(b))
		switch g.rng.Intn(5) {
		case 0:
			b[at] ^= 1 << g.rng.Intn(8)
		case 1:
			b = append(b[:at], b[at+1:]...)
		case 2:
			b = append(b[:at:at], append([]byte{byte(g.rng.Intn(256))}, b[at:]...)...)
		case 3:
			b = b[:at]
		case 4:
			end := at + g.rng.Intn(len(b)-at)
			b = append(b[:end:end], b[at:]...) // repeat a piece
		}
	}
	return b
}

func field(num, wire uint64, content ...byte) []byte {
	return append(varint(num<<3|wire), content...)
}

func varint(v uint64) []byte {
	out := []byte{}
	for v >= 0x80 {
		out = append(out, byte(v)|0x80)
		v >>= 7
	}
	return append(out, byte(v))
}

func sized(num uint64, content []byte) []byte {
	return append(field(num, 2, varint(uint64(len(content)))...), content...)
}

func join(parts ...[]byte) []byte {
	out := []byte{}
	for _, p := range parts {
		out = append(out, p...)
	}
	return out
}

// handmade lists encodings that random changes rarely reach.
func (g *gen) handmade() []Vector {
	send := func(amount, extra []byte) []byte {
		coin := join(sized(1, []byte("unibi")), amount)
		addr := []byte(sdk.AccAddress(make([]byte, 20)).String())
		return join(sized(1, addr), sized(2, addr), sized(3, coin), extra)
	}
	wrap := func(url string, value []byte) []byte {
		return join(sized(1, []byte(url)), sized(2, value))
	}
	const sendURL = "/cosmos.bank.v1beta1.MsgSend"
	five := sized(2, []byte("5"))
	body := sized(1, wrap(sendURL, send(five, nil)))
	auth := sized(2, field(2, 0, 100))
	tx := func(body, auth []byte) []byte {
		return join(sized(1, body), sized(2, auth), sized(3, []byte("sig")))
	}
	out := []Vector{}
	add := func(name string, bz []byte) { out = append(out, g.run(name, bz)) }
	add("empty", nil)
	add("plain send", tx(body, auth))
	add("fields out of order", join(sized(2, auth), sized(1, body)))
	add("body repeated", join(sized(1, body), sized(1, body), sized(2, auth)))
	add("long length prefix", join([]byte{0x0a, byte(len(body)) | 0x80, 0}, body))
	add("long tag", join([]byte{0x8a, 0}, varint(uint64(len(body))), body))
	add("unknown raw field", join(tx(body, auth), sized(4, nil)))
	add("critical body field", tx(join(body, sized(4, nil)), auth))
	add("non-critical body field", tx(join(body, field(1024, 0, 1)), auth))
	add("non-critical group", tx(join(body, field(1024, 3), field(1, 0, 1), field(1024, 4)), auth))
	add("group closed by another", tx(join(body, field(1024, 3), field(1025, 4)), auth))
	add("non-critical message field", tx(sized(1, wrap(sendURL, send(five, field(1024, 0, 1)))), auth))
	add("non-critical auth field", tx(body, join(auth, field(1024, 0, 1))))
	add("unregistered type", tx(sized(1, wrap("/cosmos.nft.v1beta1.MsgSend", nil)), auth))
	add("not a message", tx(sized(1, wrap("/cosmos.crypto.secp256k1.PubKey", nil)), auth))
	add("empty type URL", tx(sized(1, sized(2, nil)), auth))
	add("fee merged", tx(body, join(auth, sized(2, sized(3, []byte("payer"))))))
	// A malformed nested multisignature before a mode that has no signature.
	key, err := codectypes.NewAnyWithValue(&multisig.LegacyAminoPubKey{Threshold: 1})
	must(err)
	single := &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Single_{Single: &txtypes.ModeInfo_Single{Mode: 1}}}
	multi := func(modes ...*txtypes.ModeInfo) *txtypes.ModeInfo {
		return &txtypes.ModeInfo{Sum: &txtypes.ModeInfo_Multi_{Multi: &txtypes.ModeInfo_Multi{ModeInfos: modes}}}
	}
	signed := func(mode *txtypes.ModeInfo, parts ...[]byte) []byte {
		info := &txtypes.AuthInfo{
			Fee:         &txtypes.Fee{GasLimit: 100},
			SignerInfos: []*txtypes.SignerInfo{{PublicKey: key, ModeInfo: mode}},
		}
		sig := marshal(&cryptotypes.MultiSignature{Signatures: parts})
		return join(sized(1, body), sized(2, marshal(info)), sized(3, sig))
	}
	add("malformed part before a missing one", signed(multi(multi(single), single), []byte("junk")))
	add("missing part", signed(multi(single, single), []byte("a")))
	add("missing part before a malformed one", signed(multi(single, multi(single)), []byte("a")))
	// Keys sent in an unusual encoding. A payer lets the signer use direct-aux.
	payer := sized(2, join(field(2, 0, 100), sized(3, []byte(sdk.AccAddress(make([]byte, 32)).String()))))
	aux := func(name string, key []byte) {
		add("aux "+name, tx(body, join(sized(1, sized(1, key)), payer)))
	}
	point := append([]byte{2}, make([]byte, 32)...)
	const secpURL = "/cosmos.crypto.secp256k1.PubKey"
	unusual := wrap(secpURL, join(sized(1, nil), sized(1, point)))
	aux("key", wrap(secpURL, sized(1, point)))
	aux("key set twice", unusual)
	for _, member := range [][]byte{unusual, wrap(secpURL, sized(1, point))} {
		group := wrap("/cosmos.crypto.multisig.LegacyAminoPubKey", join(sized(2, member), field(1, 0, 1)))
		aux("multisig", group)
		aux("nested multisig", wrap("/cosmos.crypto.multisig.LegacyAminoPubKey", join(field(1, 0, 1), sized(2, group))))
	}
	aux("ed25519 key", wrap("/cosmos.crypto.ed25519.PubKey", sized(1, make([]byte, 32))))
	aux("ethereum key", wrap("/ethermint.crypto.v1.ethsecp256k1.PubKey", sized(1, point)))
	aux("module credential", wrap("/cosmos.auth.v1beta1.ModuleCredential",
		join(sized(2, []byte("b")), sized(1, []byte("a")), sized(2, nil))))
	// Go drops the bits of a varint above 64 in this message.
	long := func(b byte) []byte {
		return append([]byte{b | 0x80}, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x7e)
	}
	sigs := map[string][]byte{
		"long tag": join(long(0x0a), []byte{1, 'a'}), "long length": join([]byte{0x0a}, long(1), []byte("a")),
		"unknown field": join(sized(1, []byte("a")), sized(2, nil)), "cut short": {0x0a, 2, 'a'},
	}
	for _, name := range sortedKeys(sigs) {
		info := &txtypes.AuthInfo{SignerInfos: []*txtypes.SignerInfo{{PublicKey: key, ModeInfo: multi(single)}}}
		add("multisignature "+name, join(sized(1, body), sized(2, marshal(info)), sized(3, sigs[name])))
	}
	x, y := elliptic.P256().ScalarBaseMult([]byte{1})
	for prefix := range byte(7) {
		point := elliptic.MarshalCompressed(elliptic.P256(), x, y)
		point[0] = prefix
		info := sized(1, sized(1, wrap("/cosmos.crypto.secp256r1.PubKey", sized(1, point))))
		add(fmt.Sprintf("secp256r1 key prefix %d", prefix), tx(body, join(info, auth)))
	}
	bad := []byte("a\xff\xc3b\xe2\x82")
	add("invalid UTF-8 memo", tx(join(body, sized(2, bad)), auth))
	add("invalid UTF-8 recipient", tx(sized(1, wrap(sendURL, join(
		sized(1, []byte(sdk.AccAddress(make([]byte, 20)).String())), sized(2, bad)))), auth))
	add("invalid UTF-8 signer", tx(sized(1, wrap(sendURL, sized(1, bad))), auth))
	add("invalid UTF-8 label", tx(sized(1, wrap("/cosmwasm.wasm.v1.MsgInstantiateContract", join(
		sized(1, []byte(sdk.AccAddress(make([]byte, 20)).String())),
		field(3, 0, 1), sized(4, bad), sized(5, []byte("{}"))))), auth))
	add("invalid UTF-8 fee denom", tx(body, sized(2, sized(1, join(sized(1, bad), five)))))
	add("memo repeated", tx(join(body, sized(2, []byte("a")), sized(2, []byte("b"))), auth))
	add("gas limit overflows", tx(body, sized(2, field(2, 0, 255, 255, 255, 255, 255, 255, 255, 255, 255, 2))))
	add("gas limit packed", tx(body, sized(2, field(2, 2, 1, 5))))
	for _, amount := range []string{
		"0x10", "010", "0b11", "0o17", "1_000", "_1", "1_", "1__0", "0x_f", "+7", "-7", "-0", "",
		" 1", "1.0", "0x", "09", "1e3", "0", "00", "0_7",
		new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).String(),
		new(big.Int).Lsh(big.NewInt(1), 256).String(),
		strings.Repeat("9", 200), "0x" + strings.Repeat("0", 200) + "1",
	} {
		add("amount "+amount, tx(sized(1, wrap(sendURL, send(sized(2, []byte(amount)), nil))), auth))
	}
	add("amount set twice", tx(sized(1, wrap(sendURL, send(join(five, sized(2, nil)), nil))), auth))
	pin := func(ids ...[]byte) []byte {
		addr := []byte(sdk.AccAddress(make([]byte, 20)).String())
		return tx(sized(1, wrap("/cosmwasm.wasm.v1.MsgPinCodes", join(sized(1, addr), join(ids...)))), auth)
	}
	add("packed and single ids", pin(sized(2, []byte{1, 2, 3}), field(2, 0, 9)))
	add("packed id overflows", pin(sized(2, []byte{255, 255, 255, 255, 255, 255, 255, 255, 255, 126})))
	add("packed id cut short", pin(sized(2, []byte{1, 128})))
	add("packed id runs into the next field", pin(sized(2, []byte{1, 128}), field(2, 0, 9)))
	sign := func(name string, msg proto.Message) {
		wrapped, err := codectypes.NewAnyWithValue(msg)
		must(err)
		add("amino "+name, tx(join(sized(1, marshal(wrapped)), sized(2, []byte("memo"))), auth))
	}
	from, to := sdk.AccAddress(make([]byte, 20)), sdk.AccAddress(make([]byte, 32))
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 5))
	bankSend := banktypes.NewMsgSend(from, to, coins)
	exec := authz.NewMsgExec(from, []sdk.Msg{bankSend, bankSend})
	nested := authz.NewMsgExec(from, []sdk.Msg{&exec})
	sign("exec of sends", &exec)
	sign("exec of an exec", &nested)
	expires := time.Date(2030, 1, 2, 3, 4, 5, 60, time.UTC)
	grants := map[string]authz.Authorization{
		"grant generic": authz.NewGenericAuthorization(sendURL),
		"grant send":    banktypes.NewSendAuthorization(coins, []sdk.AccAddress{to}),
	}
	for _, name := range sortedKeys(grants) {
		msg, err := authz.NewMsgGrant(from, to, grants[name], &expires)
		must(err)
		sign(name, msg)
	}
	add("amino validator without commission limits", tx(sized(1, wrap("/cosmos.staking.v1beta1.MsgCreateValidator", join(
		sized(2, join(sized(1, []byte("1")), sized(2, nil))), sized(3, []byte("1")),
		sized(4, []byte(from.String())), sized(5, []byte(sdk.ValAddress(from).String())),
		sized(6, wrap("/cosmos.crypto.ed25519.PubKey", sized(1, make([]byte, 32)))),
		sized(7, join(sized(1, []byte("unibi")), five))))), auth))
	// The hash is written as hex. The message signs only inside another one.
	add("amino exec of an IBC client upgrade", tx(sized(1, wrap("/cosmos.authz.v1beta1.MsgExec",
		sized(2, wrap("/ibc.core.client.v1.MsgUpgradeClient", join(
			sized(2, wrap("/ibc.lightclients.localhost.v2.ClientState", nil)),
			sized(3, wrap("/ibc.lightclients.tendermint.v1.ConsensusState", sized(3, []byte{0xab, 1})))))))), auth))
	// A validator has a key of an interface that amino does not know, here unset.
	add("amino exec of an IBC client update with a validator", tx(sized(1, wrap("/cosmos.authz.v1beta1.MsgExec",
		sized(2, wrap("/ibc.core.client.v1.MsgUpdateClient",
			sized(2, wrap("/ibc.lightclients.tendermint.v1.Header", sized(2, sized(1, nil)))))))), auth))
	member := &secp256k1.PubKey{Key: append([]byte{3}, make([]byte, 32)...)}
	keys := map[string]cryptotypes.PubKey{
		"validator with ed25519 key":  &ed25519.PubKey{Key: make([]byte, 32)},
		"validator with multisig key": multisig.NewLegacyAminoPubKey(1, []cryptotypes.PubKey{member, member}),
	}
	for _, name := range sortedKeys(keys) {
		msg, err := stakingtypes.NewMsgCreateValidator(sdk.ValAddress(from), keys[name],
			sdk.NewInt64Coin("unibi", 5), stakingtypes.Description{Moniker: "m"},
			stakingtypes.NewCommissionRates(sdkmath.LegacyZeroDec(), sdkmath.LegacyOneDec(), sdkmath.LegacyZeroDec()),
			sdkmath.OneInt())
		must(err)
		sign(name, msg)
	}
	return out
}

func (g *gen) ethVector(name string, bz []byte, negative bool) EthVector {
	v := EthVector{Name: name, Msg: hex.EncodeToString(bz)}
	decoded := &evm.MsgEthereumTx{}
	must(g.cfg.Codec.Unmarshal(bz, decoded))
	check := func(kind evm.TxGasKind) string {
		return attempt(func() (string, error) {
			_, _, err := decoded.Validate(kind)
			return "ok", err
		})
	}
	v.Default, v.ZeroGas = check(evm.TxGasKind_Default), check(evm.TxGasKind_ZeroGas)
	if !negative {
		tx := decoded.AsTransaction()
		v.Hash = tx.Hash().Hex()
		v.Sender = "sdk/24"
		signer := gethcore.MakeSigner(evm.EthereumConfig(big.NewInt(g.chain)), big.NewInt(1), 1)
		if from, err := signer.Sender(tx); err == nil {
			v.Sender = strings.ToLower(from.Hex())
		}
	}
	return v
}

// RawTx is one transaction from a block, as mainnet.py writes it.
type RawTx struct {
	Height int64  `json:"height"`
	Index  int    `json:"index"`
	Tx     []byte `json:"tx"`
}

// realVectors records what Go does with transactions from a chain.
func (g *gen) realVectors(txs []RawTx) (out []Vector, ethereum []EthVector) {
	for _, raw := range txs {
		name := fmt.Sprintf("%d/%d", raw.Height, raw.Index)
		v := g.run(name, raw.Tx)
		tx, err := g.cfg.TxConfig.TxDecoder()(raw.Tx)
		if err != nil {
			v.Types = err.Error()
			out = append(out, v)
			continue
		}
		types := []string{}
		for _, msg := range tx.GetMsgs() {
			types = append(types, sdk.MsgTypeURL(msg))
			if msg, ok := msg.(*evm.MsgEthereumTx); ok {
				ethereum = append(ethereum, g.ethVector(name, marshal(msg), false))
			}
		}
		v.Types = strings.Join(types, " ")
		out = append(out, v)
	}
	return out, ethereum
}

func (g *gen) ethVectors(n int) []EthVector {
	out := []EthVector{}
	add := func(name string, bz []byte, negative bool) {
		out = append(out, g.ethVector(name, bz, negative))
	}
	capped := func(caps ...[]byte) []byte {
		value := join(sized(1, []byte("6930")), join(caps...), field(5, 0, 100))
		return sized(1, join(sized(1, []byte("/eth.evm.v1.DynamicFeeTx")), sized(2, value)))
	}
	five := []byte("5")
	add("both caps empty", capped(sized(3, nil), sized(4, nil)), false)
	add("tip cap empty", capped(sized(3, nil), sized(4, five)), false)
	add("fee cap empty", capped(sized(3, five), sized(4, nil)), false)
	add("fee cap absent", capped(sized(3, nil)), false)
	add("tip cap absent", capped(sized(4, nil)), false)
	for i := range n {
		key, err := crypto.ToECDSA(crypto.Keccak256([]byte(fmt.Sprint("key", g.rng.Intn(3)))))
		must(err)
		msg, negative := g.ethMsg(key)
		add(fmt.Sprintf("eth %d", i), marshal(msg), negative)
	}
	return out
}

// ethMsg builds a signed message, then sometimes breaks one part of it.
func (g *gen) ethMsg(key *ecdsa.PrivateKey) (msg *evm.MsgEthereumTx, negative bool) {
	chain := big.NewInt(pick[int64](g, 6930, 6930, 6930, 1))
	var to *gethcommon.Address
	if g.rng.Intn(4) > 0 {
		to = &gethcommon.Address{1, 0xab, byte(g.rng.Intn(256))}
	}
	value := new(big.Int).SetUint64(g.uint64())
	price := pick(g, big.NewInt(0), big.NewInt(1e12), new(big.Int).Lsh(big.NewInt(1), 240))
	gas := pick[uint64](g, 21_000, 21_000, 0, 1<<63, 1<<63-1)
	data := g.bytes(pick(g, 1, 80, 300))
	list := gethcore.AccessList{}
	for range g.rng.Intn(3) {
		list = append(list, gethcore.AccessTuple{StorageKeys: make([]gethcommon.Hash, g.rng.Intn(3))})
	}
	inner := pick[gethcore.TxData](g,
		&gethcore.LegacyTx{Nonce: g.uint64(), GasPrice: price, Gas: gas, To: to, Value: value, Data: data},
		&gethcore.AccessListTx{ChainID: chain, Nonce: 3, GasPrice: price, Gas: gas, To: to, Value: value, Data: data, AccessList: list},
		&gethcore.DynamicFeeTx{ChainID: chain, Nonce: 4, GasTipCap: big.NewInt(g.rng.Int63n(2e12)), GasFeeCap: price, Gas: gas, To: to, Value: value, Data: data, AccessList: list},
	)
	signer := gethcore.LatestSignerForChainID(chain)
	if g.rng.Intn(4) == 0 && gethcore.NewTx(inner).Type() == gethcore.LegacyTxType {
		signer = gethcore.HomesteadSigner{}
	}
	tx, err := gethcore.SignNewTx(key, signer, inner)
	must(err)
	msg = &evm.MsgEthereumTx{}
	must(msg.FromEthereumTx(tx))
	if g.rng.Intn(2) == 0 {
		return msg, false
	}

	txData, err := evm.UnpackTxData(msg.Data)
	must(err)
	data2 := reflect.ValueOf(txData).Elem()
	set := func(name string, v any) {
		if f := data2.FieldByName(name); f.IsValid() {
			f.Set(reflect.ValueOf(v))
		}
	}
	neg := sdkmath.NewInt(-1)
	rehash := true
	switch g.rng.Intn(13) {
	case 0:
		msg.Hash, rehash = strings.ToUpper(msg.Hash), false
	case 1:
		msg.From = pick(g, "nope", "0x"+strings.Repeat("a", 40), strings.Repeat("B", 40))
	case 2:
		msg.Size_ = 1
	case 3:
		set("Amount", &neg)
		negative = true
	case 4:
		set("GasPrice", (*sdkmath.Int)(nil))
		set("GasFeeCap", (*sdkmath.Int)(nil))
	case 5:
		set("ChainID", (*sdkmath.Int)(nil))
	case 6:
		set("To", pick(g, "0x12", "zz", strings.Repeat("1", 40), "0X"+strings.Repeat("c", 40), "0x"+strings.Repeat("g", 40)))
	case 7:
		set("V", pick(g, []byte{}, []byte{0, 27}, []byte{1}, []byte{2}, []byte{26}, []byte{34}, []byte{35}, []byte{36}, g.bytes(9), append([]byte{1}, make([]byte, 40)...)))
	case 8:
		set("R", pick(g, []byte{}, []byte{0, 0, 1}, g.bytes(33), crypto.S256().Params().N.Bytes()))
	case 9:
		s := new(big.Int).Sub(crypto.S256().Params().N, new(big.Int).SetBytes(data2.FieldByName("S").Bytes()))
		set("S", s.Bytes()) // the other valid s, which Homestead forbids
	case 10:
		set("S", append(make([]byte, 5), data2.FieldByName("S").Bytes()...))
	case 11:
		set("Accesses", evm.AccessList{{Address: "0xabc", StorageKeys: []string{"0x1", "junk", "0x" + strings.Repeat("5", 70)}}})
	case 12:
		set("Amount", (*sdkmath.Int)(nil))
	}
	msg.Data, err = evm.PackTxData(txData)
	must(err)
	if rehash && !negative {
		msg.Hash = msg.AsTransaction().Hash().Hex()
	}
	return msg, negative
}

// execVectors puts every type of message inside a MsgExec, which signs with
// amino JSON even if the message alone does not.
func (g *gen) execVectors(perMessage int) (out []Vector) {
	for _, url := range g.schema.Interfaces[msgInterface] {
		for i := range perMessage {
			exec := sized(2, marshal(g.message(url[1:], 0)))
			bz := g.tx(&codectypes.Any{TypeUrl: "/cosmos.authz.v1beta1.MsgExec", Value: exec})
			out = append(out, g.run(fmt.Sprintf("exec of %s %d", url[1:], i), bz))
		}
	}
	return out
}

func (g *gen) vectors(perMessage, mutations int) (out []Vector) {
	out = g.handmade()
	corpus := [][]byte{}
	for _, url := range g.schema.Interfaces[msgInterface] {
		if url == "/eth.evm.v1.MsgEthereumTx" {
			continue
		}
		name := strings.TrimPrefix(url, "/")
		signed := g.schema.Messages[name].Codec == ""
		for i := 0; i < perMessage || !signed; i++ {
			if i == 2000 {
				panic("no " + name + " that signs with amino JSON")
			}
			bz := g.tx(g.message(name, 0))
			v := g.run(fmt.Sprintf("%s %d", name, i), bz)
			// Past perMessage, look only for one that amino JSON can sign.
			amino := v.Amino != "" && !strings.HasPrefix(v.Amino, "sdk/") &&
				!strings.HasPrefix(v.Amino, "undefined/")
			if i < perMessage || amino {
				corpus = append(corpus, bz)
				out = append(out, v)
			}
			signed = signed || amino
		}
	}
	for i := range mutations {
		out = append(out, g.run(fmt.Sprintf("mutation %d", i), g.mutate(pick(g, corpus...))))
	}
	return out
}
