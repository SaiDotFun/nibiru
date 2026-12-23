// Command messages writes every message that a transaction can hold, encoded
// and as the JSON of Go's REST server. From the repo root:
//
//	go run ./node/crates/grpc/testdata/messages > node/crates/grpc/testdata/messages.jsonl
package main

import (
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"os"
	"reflect"
	"sort"
	"strings"
	"time"

	gateway "github.com/cosmos/gogogateway"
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

func main() {
	registry := app.MakeEncodingConfig().InterfaceRegistry
	var marshaler runtime.Marshaler = &gateway.JSONPb{
		EmitDefaults: true, OrigName: true, AnyResolver: registry,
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
					text, err = marshaler.Marshal(&decoded)
					line["json"] = string(text)
				}
			}
			if err != nil {
				line["error"] = err.Error()
			}
			check(out.Encode(line))
		}
	}
}
