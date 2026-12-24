// Command messages writes every message that a transaction can hold, encoded
// and as the JSON of Go's REST server. From the repo root:
//
//	go run ./node/crates/grpc/testdata/messages > node/crates/grpc/testdata/messages.jsonl
package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	gateway "github.com/cosmos/gogogateway"
	"github.com/cosmos/gogoproto/jsonpb"
	"github.com/cosmos/gogoproto/proto"
	"github.com/grpc-ecosystem/grpc-gateway/runtime"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
)

const maxDepth = 6

var anyKey = func() *types.Any {
	key, err := types.NewAnyWithValue(&ed25519.PubKey{Key: make([]byte, 32)})
	check(err)
	return key
}()

// fill sets every field that v can reach. n varies the values.
func fill(v reflect.Value, n int64, depth int) {
	if !v.CanSet() || depth > maxDepth {
		return
	}
	name := v.Type().String()
	switch {
	case v.Type() == reflect.TypeOf(types.Any{}):
		v.Set(reflect.ValueOf(*anyKey))
		return
	case v.Type() == reflect.TypeOf(time.Time{}):
		v.Set(reflect.ValueOf(time.Unix(1_700_000_000+n, 120_000_000*n).UTC()))
		return
	case v.Type() == reflect.TypeOf(time.Duration(0)):
		v.SetInt(int64(time.Second)*n + 5_000_000)
		return
	case name == "types.RawContractMessage":
		v.SetBytes([]byte(`{ "a": [1, "<b>"] }`))
		return
	}
	// Custom types of gogoproto read their own encoding.
	if v.CanAddr() && v.Kind() == reflect.Struct {
		custom, ok := v.Addr().Interface().(interface{ Unmarshal([]byte) error })
		if _, message := v.Addr().Interface().(proto.Message); ok && !message {
			point, err := hex.DecodeString("036b17d1f2e12c4247f8bce6e563a440f277037d812deb33a0f4a13945d898c296")
			check(err)
			for _, value := range [][]byte{
				[]byte("1234567890123456789012"), // a number
				[]byte("77777777777777777777"),   // an Ethereum address
				point,                            // a P-256 key
				point[1:],
			} {
				if custom.Unmarshal(value) == nil {
					return
				}
			}
			panic("cannot fill " + name + ": " + custom.Unmarshal([]byte("1")).Error())
		}
	}
	switch v.Kind() {
	case reflect.Bool:
		v.SetBool(true)
	case reflect.Int32, reflect.Int64:
		if _, enum := v.Interface().(interface{ EnumDescriptor() ([]byte, []int) }); enum {
			v.SetInt(1)
			return
		}
		v.SetInt(-n)
	case reflect.Uint32, reflect.Uint64:
		v.SetUint(uint64(n) + 7)
	case reflect.Float64:
		v.SetFloat([]float64{0.5, 1234567, 1e21, 2.5e-7}[n%4])
	case reflect.Array:
		for i := 0; i < v.Len(); i++ {
			fill(v.Index(i), n, depth+1)
		}
	case reflect.String:
		v.SetString("a\"<é>\u2028" + string(rune('a'+n)))
	case reflect.Pointer:
		v.Set(reflect.New(v.Type().Elem()))
		fill(v.Elem(), n, depth+1)
	case reflect.Slice:
		if v.Type().Elem().Kind() == reflect.Uint8 {
			bytes := reflect.ValueOf([]byte{0xfb, 0xff, byte(n)})
			list := reflect.MakeSlice(v.Type(), 3, 3)
			for i := 0; i < 3; i++ {
				list.Index(i).SetUint(bytes.Index(i).Uint())
			}
			v.Set(list)
			return
		}
		if depth == maxDepth {
			return
		}
		list := reflect.MakeSlice(v.Type(), 2, 2)
		fill(list.Index(0), n+1, depth+1)
		fill(list.Index(1), n+2, depth+1)
		v.Set(list)
	case reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			if !strings.HasPrefix(v.Type().Field(i).Name, "XXX_") {
				fill(v.Field(i), n+int64(i%5), depth+1)
			}
		}
		oneofs, ok := v.Addr().Interface().(interface{ XXX_OneofWrappers() []interface{} })
		if !ok {
			return
		}
		for i := 0; i < v.NumField(); i++ {
			for _, wrapper := range oneofs.XXX_OneofWrappers() {
				typ := reflect.TypeOf(wrapper)
				if v.Field(i).Kind() == reflect.Interface && typ.Implements(v.Field(i).Type()) {
					choice := reflect.New(typ.Elem())
					fill(choice.Elem(), n, depth+1)
					v.Field(i).Set(choice)
					break
				}
			}
		}
	}
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

// inputs are bodies that people may write, or that must be refused.
var inputs = []string{
	`{}`, `null`, `[]`, `{"memo":"a"} `, `{"memo":null}`, `{"memo":1}`, `{"memo":"\u00e9\n"}`,
	`{"timeoutHeight":5}`, `{"timeout_height":"5"}`, `{"timeout_height":null}`,
	`{"timeout_height":"5","timeoutHeight":"6"}`, `{"timeout_height":""}`,
	`{"timeout_height":-1}`, `{"timeout_height":1.0}`, `{"timeout_height":"x"}`,
	`{"unknown":1}`, `{"messages":null}`, `{"messages":{}}`, `{"messages":[{}]}`,
	`{"messages":[{"@type":"/no.such.Type"}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","other":1}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","fromAddress":"a","amount":[{"denom":"u","amount":"7"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"-0"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"-12"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"+12"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":""}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"1.5"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":5}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":null}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"115792089237316195423570985008687907853269984665640564039457584007913129639935"}]}]}`,
	`{"messages":[{"@type":"/cosmos.bank.v1beta1.MsgSend","amount":[{"denom":"u","amount":"115792089237316195423570985008687907853269984665640564039457584007913129639936"}]}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgExecuteContract","msg":{ "b" : "<&>\u003c", "a": [ 1.50, null ] }}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgExecuteContract","msg":null}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgExecuteContract","msg":"eyJhIjoxfQ=="}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","wasm_byte_code":"AAE="}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","wasm_byte_code":"AAE"}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","wasm_byte_code":"__8="}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","instantiate_permission":{"permission":"Everybody"}}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","instantiate_permission":{"permission":"Other"}}]}`,
	`{"messages":[{"@type":"/cosmwasm.wasm.v1.MsgStoreCode","instantiate_permission":{"permission":3}}]}`,
	`{"messages":[{"@type":"/cosmos.gov.v1.MsgVote","proposal_id":"1","option":"VOTE_OPTION_YES"}]}`,
	`{"messages":[{"@type":"/cosmos.gov.v1.MsgVote","proposal_id":1,"option":3}]}`,
	`{"messages":[{"@type":"/cosmos.gov.v1.MsgVote","option":"3"}]}`,
	`{"messages":[{"@type":"/cosmos.gov.v1.MsgVote","option":"YES"}]}`,
	`{"messages":[{"@type":"/cosmos.gov.v1.MsgVote","option":-1}]}`,
	`{"messages":[{"@type":"/google.protobuf.Duration"}]}`,
}

// The largest integer of 256 bits, and one more.
var limits = strings.NewReplacer(
	"MAX", "115792089237316195423570985008687907853269984665640564039457584007913129639935",
	"OVER", "115792089237316195423570985008687907853269984665640564039457584007913129639936",
)

func init() {
	for _, text := range []string{
		`"1h30.5s"`, `"-1.5s"`, `"+2m"`, `"300ms"`, `"1us2ns"`, `"0"`, `"0s"`, `"5"`, `""`, `"s"`, `".5s"`,
		`"5.s"`, `".s"`, `"-"`, `"1d"`, `"9999999h"`, `5`, `null`, `"1s "`, `"0.1234567891s"`,
	} {
		inputs = append(inputs, `{"messages":[{"@type":"/cosmos.gov.v1.MsgUpdateParams","params":{"voting_period":`+text+`}}]}`)
	}
	for _, text := range []string{
		`"2024-02-29T12:34:56Z"`, `"2023-02-29T12:34:56Z"`, `"2024-01-01T00:00:00.123456789Z"`,
		`"2024-01-01T00:00:00.1Z"`, `"2024-01-01T00:00:00.1234567899Z"`, `"2024-01-01T00:00:00+07:00"`,
		`"2024-01-01T00:00:00-01:30"`, `"2024-01-01T00:00:00"`, `"2024-01-01 00:00:00Z"`, `"1969-12-31T23:59:59.5Z"`,
		`"0001-01-01T00:00:00Z"`, `"2024-13-01T00:00:00Z"`, `"2024-01-01T24:00:00Z"`, `"2024-01-01T00:00:60Z"`,
		`"2024-01-01T00:00:00.Z"`, `"2024-01-01T00:00:00+0700"`, `"2024-01-01T00:00:00+25:00"`, `""`, `null`, `1`,
	} {
		inputs = append(inputs, `{"messages":[{"@type":"/cosmos.authz.v1beta1.MsgGrant","grant":{"expiration":`+text+`}}]}`)
	}
	for _, text := range []string{
		`"1"`, `"1.5"`, `"-0.000000000000000001"`, `"0.0000000000000000001"`, `".5"`, `"5."`, `"1.2.3"`, `"-0.0"`,
		`"+1.5"`, `""`, `null`, `1`, `"1e3"`, `"00.10"`,
		`"MAX"`, `"MAX.000000000000000001"`, `"MAX.999999999999999999"`, `"OVER"`, `"66749594872528440074844428317798503581334516323645399060845050244444366430645.017188217565216767"`,
		`"66749594872528440074844428317798503581334516323645399060845050244444366430645.017188217565216768"`,
	} {
		inputs = append(inputs, `{"messages":[{"@type":"/cosmos.staking.v1beta1.MsgCreateValidator","commission":{"rate":`+limits.Replace(text)+`}}]}`)
	}
	for _, text := range []string{
		`"0x7D4B7B8CA7E1a24928Bb96D59249c7a5bd1DfBe6"`, `"7d4b7b8ca7e1a24928bb96d59249c7a5bd1dfbe6"`,
		`"0X7D4B7B8CA7E1a24928Bb96D59249c7a5bd1DfBe6"`, `"0x7D"`, `""`, `null`,
	} {
		inputs = append(inputs, `{"messages":[{"@type":"/eth.evm.v1.MsgConvertCoinToEvm","to_eth_addr":`+text+`}]}`)
	}
}

func main() {
	registry := app.MakeEncodingConfig().InterfaceRegistry
	var marshaler runtime.Marshaler = &gateway.JSONPb{
		EmitDefaults: true, OrigName: true, AnyResolver: registry,
	}
	// read adds what Go encodes after reading the line's JSON.
	read := func(line map[string]string) {
		defer func() {
			if r := recover(); r != nil {
				line["read_error"] = fmt.Sprint(r)
			}
		}()
		var body tx.TxBody
		reader := jsonpb.Unmarshaler{AnyResolver: registry}
		err := reader.Unmarshal(strings.NewReader(line["json"]), &body)
		if err == nil {
			var bytes []byte
			if bytes, err = proto.Marshal(&body); err == nil {
				line["read"] = base64.StdEncoding.EncodeToString(bytes)
			}
		}
		if err != nil {
			line["read_error"] = err.Error()
		}
	}
	urls := map[string]bool{}
	for _, iface := range registry.ListAllInterfaces() {
		for _, url := range registry.ListImplementations(iface) {
			// The registry also lists responses, which no transaction holds.
			urls[url] = !strings.HasSuffix(url, "Response")
		}
	}
	var sorted []string
	for url, wanted := range urls {
		if wanted {
			sorted = append(sorted, url)
		}
	}
	sort.Strings(sorted)
	out := json.NewEncoder(os.Stdout)
	out.SetEscapeHTML(false)
	for _, url := range sorted {
		for _, filled := range []bool{false, true} {
			message, err := registry.Resolve(url)
			check(err)
			if filled {
				fill(reflect.ValueOf(message).Elem(), 1, 0)
			}
			line := map[string]string{"type": url}
			packed, err := types.NewAnyWithValue(message)
			if err == nil {
				var body []byte
				body, err = proto.Marshal(&tx.TxBody{Messages: []*types.Any{packed}})
				check(err)
				line["body"] = base64.StdEncoding.EncodeToString(body)
				// As the server does, from the bytes.
				var decoded tx.TxBody
				if err = decoded.Unmarshal(body); err == nil {
					var text []byte
					if text, err = marshaler.Marshal(&decoded); err == nil {
						line["json"] = string(text)
						read(line)
					}
				}
			}
			if err != nil {
				line["error"] = err.Error()
			}
			check(out.Encode(line))
		}
	}
	for _, input := range inputs {
		line := map[string]string{"type": "input", "json": input}
		read(line)
		check(out.Encode(line))
	}
}
