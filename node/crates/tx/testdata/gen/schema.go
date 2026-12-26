package main

import (
	"bytes"
	"compress/gzip"
	"encoding"
	"encoding/json"
	"fmt"
	"io"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"unsafe"

	"github.com/cosmos/gogoproto/proto"
	"github.com/cosmos/gogoproto/protoc-gen-gogo/descriptor"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	authzcodec "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz/codec"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"
	govcodec "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/codec"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	transfertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/types"
	consensustypes "github.com/NibiruChain/nibiru/v2/x/consensus/types"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// Field describes one protobuf field and how amino JSON writes it. Zero values
// are omitted. Short keys keep the file small.
type Field struct {
	Num      int32  `json:"n"`
	Kind     string `json:"t"`           // descriptor type, for example "uint64"
	Message  string `json:"m,omitempty"` // full name when Kind is "message"
	Repeated bool   `json:"r,omitempty"`
	Pointer  bool   `json:"p,omitempty"` // Go keeps nil apart from zero
	Oneof    int32  `json:"x,omitempty"` // 1-based group; a new member replaces the old
	Group    string `json:"g,omitempty"` // Go name of the oneof
	Custom   string `json:"c,omitempty"` // Go type with its own encoding
	Name     string `json:"j"`           // JSON name
	Omit     bool   `json:"o,omitempty"` // omitempty
	Packed   bool   `json:"u,omitempty"` // an Any that Go never unpacks
}

// AnyPath is a field path from a message to an Any that Go unpacks, and the
// interface the packed type must implement.
type AnyPath struct {
	Path  []int32 `json:"path"`
	Iface string  `json:"iface"`
}

// Signer is a field holding a required signer's address.
type Signer struct {
	Path      []int32 `json:"path"`
	Validator bool    `json:"validator,omitempty"`
	Panics    bool    `json:"panics,omitempty"` // on a malformed address
}

type Message struct {
	Fields  []Field   `json:"fields"`
	Anys    []AnyPath `json:"anys,omitempty"`
	Signers []Signer  `json:"signers,omitempty"`
	Codec   string    `json:"codec,omitempty"` // names for GetSignBytes, or "proto"
}

type Schema struct {
	Interfaces map[string][]string          `json:"interfaces"`
	Codecs     map[string]map[string]string `json:"codecs"`
	Messages   map[string]*Message          `json:"messages"`

	// wrappers names the Go structs that hold oneof members, as "message#field".
	wrappers map[reflect.Type]string
}

// aminoCodecs maps a proto package prefix to the codec its messages sign with.
// The final dot keeps cosmos.auth apart from cosmos.authz.
var aminoCodecs = map[string]*codec.LegacyAmino{
	"cosmos.auth.":               authtypes.ModuleCdc.LegacyAmino,
	"cosmos.authz.":              authzcodec.ModuleCdc.LegacyAmino,
	"cosmos.bank.":               banktypes.ModuleCdc.LegacyAmino,
	"cosmos.consensus.":          consensustypes.ModuleCdc.LegacyAmino,
	"cosmos.crisis.":             crisistypes.ModuleCdc.LegacyAmino,
	"cosmos.distribution.":       distrtypes.ModuleCdc.LegacyAmino,
	"cosmos.evidence.":           evidencetypes.ModuleCdc.LegacyAmino,
	"cosmos.feegrant.":           feegrant.ModuleCdc.LegacyAmino,
	"cosmos.gov.":                govcodec.ModuleCdc.LegacyAmino,
	"cosmos.slashing.":           slashingtypes.ModuleCdc.LegacyAmino,
	"cosmos.staking.":            stakingtypes.ModuleCdc.LegacyAmino,
	"cosmos.upgrade.":            upgradetypes.ModuleCdc.LegacyAmino,
	"cosmwasm.wasm.":             wasmtypes.ModuleCdc.LegacyAmino,
	"eth.evm.":                   evm.AminoCdc.LegacyAmino,
	"ibc.applications.transfer.": transfertypes.AminoCdc.LegacyAmino,
	"nibiru.devgas.":             devgastypes.AminoCdc.LegacyAmino,
	"nibiru.inflation.":          mint.ModuleCdc.LegacyAmino,
	"nibiru.oracle.":             oracletypes.ModuleCdc.LegacyAmino,
}

func codecOf(name string) string {
	for prefix := range aminoCodecs {
		if strings.HasPrefix(name, prefix) {
			return prefix
		}
	}
	return "proto" // signs over protobuf JSON instead of amino JSON
}

// aminoNames reads the registered names, which go-amino keeps private.
func (s *Schema) aminoNames(cdc *codec.LegacyAmino) map[string]string {
	infos := reflect.ValueOf(cdc.Amino).Elem().FieldByName("concreteInfos")
	infos = reflect.NewAt(infos.Type(), unsafe.Pointer(infos.UnsafeAddr())).Elem()
	names := map[string]string{}
	for i := 0; i < infos.Len(); i++ {
		info := infos.Index(i).Elem()
		typ := info.FieldByName("Type").Interface().(reflect.Type)
		if msg, ok := reflect.New(typ).Interface().(proto.Message); ok {
			names[proto.MessageName(msg)] = info.FieldByName("Name").String()
		} else if wrapper, ok := s.wrappers[typ]; ok {
			names[wrapper] = info.FieldByName("Name").String()
		}
	}
	return names
}

func fileOf(zipped []byte) *descriptor.FileDescriptorProto {
	r, err := gzip.NewReader(bytes.NewReader(zipped))
	must(err)
	raw, err := io.ReadAll(r)
	must(err)
	file := new(descriptor.FileDescriptorProto)
	must(proto.Unmarshal(raw, file))
	return file
}

func descriptorOf(msg proto.Message) *descriptor.DescriptorProto {
	zipped, path := msg.(interface{ Descriptor() ([]byte, []int) }).Descriptor()
	file := fileOf(zipped)
	d := file.MessageType[path[0]]
	for _, i := range path[1:] {
		d = d.NestedType[i]
	}
	return d
}

var (
	jsonMarshaler = reflect.TypeOf((*json.Marshaler)(nil)).Elem()
	textMarshaler = reflect.TypeOf((*encoding.TextMarshaler)(nil)).Elem()
	anyType       = reflect.TypeOf(&codectypes.Any{})
)

var customNames = map[string]string{
	"math.Int": "int", "math.LegacyDec": "dec",
	"time.Time": "time", "time.Duration": "duration",
	"eth.EIP55Addr": "eip55", "types.Pair": "pair",
	"types.RawContractMessage": "raw", "types.AccessType": "access",
	"secp256r1.ecdsaPK": "p256", "types.Coins": "coins",
	"bytes.HexBytes": "hex",
}

func customName(t reflect.Type) string {
	if name, ok := customNames[t.String()]; ok {
		return name
	}
	if t.Kind() == reflect.Struct && !reflect.PointerTo(t).Implements(jsonMarshaler) {
		return ""
	}
	if t == anyType.Elem() {
		return ""
	}
	if reflect.PointerTo(t).Implements(jsonMarshaler) || t.Implements(textMarshaler) {
		return "other" // no message that signs has one, not even inside another
	}
	return ""
}

func tagNumber(tag string) (int32, bool) {
	parts := strings.Split(tag, ",")
	if len(parts) < 2 {
		return 0, false
	}
	n, err := strconv.Atoi(parts[1])
	return int32(n), err == nil
}

// goFields indexes a struct's fields by protobuf number, including the
// wrapper structs that hold oneof members.
func goFields(msg proto.Message) map[int32]reflect.StructField {
	out := map[int32]reflect.StructField{}
	add := func(t reflect.Type) {
		for i := 0; i < t.NumField(); i++ {
			if n, ok := tagNumber(t.Field(i).Tag.Get("protobuf")); ok {
				out[n] = t.Field(i)
			}
		}
	}
	add(reflect.TypeOf(msg).Elem())
	if w, ok := msg.(interface{ XXX_OneofWrappers() []interface{} }); ok {
		for _, wrapper := range w.XXX_OneofWrappers() {
			add(reflect.TypeOf(wrapper).Elem())
		}
	}
	return out
}

// oneof records the wrapper of a oneof member and returns the name of the Go
// field that holds it.
func (s *Schema) oneof(msg proto.Message, name string, num int32) string {
	for _, w := range msg.(interface{ XXX_OneofWrappers() []interface{} }).XXX_OneofWrappers() {
		typ := reflect.TypeOf(w)
		if n, _ := tagNumber(typ.Elem().Field(0).Tag.Get("protobuf")); n != num {
			continue
		}
		s.wrappers[typ.Elem()] = fmt.Sprintf("%s#%d", name, num)
		holder := reflect.TypeOf(msg).Elem()
		for i := 0; i < holder.NumField(); i++ {
			f := holder.Field(i)
			if f.Type.Kind() == reflect.Interface && typ.Implements(f.Type) {
				return f.Name
			}
		}
	}
	panic(fmt.Sprintf("%s: no oneof holds field %d", name, num))
}

func (s *Schema) add(name string) {
	if s.Messages[name] != nil {
		return
	}
	typ := proto.MessageType(name)
	if typ == nil {
		panic("no Go type for " + name)
	}
	msg := reflect.New(typ.Elem()).Interface().(proto.Message)
	m := &Message{Fields: []Field{}}
	s.Messages[name] = m
	fields := goFields(msg)
	for _, d := range descriptorOf(msg).Field {
		f := Field{
			Num:      d.GetNumber(),
			Kind:     strings.ToLower(strings.TrimPrefix(d.GetType().String(), "TYPE_")),
			Repeated: d.IsRepeated(),
		}
		if d.OneofIndex != nil {
			f.Oneof = *d.OneofIndex + 1
			f.Group = s.oneof(msg, name, f.Num)
		}
		if f.Kind == "message" {
			f.Message = strings.TrimPrefix(d.GetTypeName(), ".")
			s.add(f.Message)
		}
		g, ok := fields[f.Num]
		if !ok {
			panic(fmt.Sprintf("%s has no Go field %d", name, f.Num))
		}
		tag := strings.Split(g.Tag.Get("json"), ",")
		f.Name, f.Omit = tag[0], len(tag) > 1 && tag[1] == "omitempty"
		t := g.Type
		if f.Repeated {
			f.Custom = customName(t)
			t = t.Elem()
		}
		f.Pointer = t.Kind() == reflect.Pointer
		if f.Pointer {
			t = t.Elem()
		}
		if f.Custom == "" {
			f.Custom = customName(t)
		}
		m.Fields = append(m.Fields, f)
	}
}

func (s *Schema) markPacked(name string, path []int32) {
	fields := s.Messages[name].Fields
	for i := range fields {
		if fields[i].Num != path[0] {
			continue
		}
		if len(path) == 1 {
			fields[i].Packed = true
		} else {
			s.markPacked(fields[i].Message, path[1:])
		}
	}
}

type recorder struct{ seen map[string]reflect.Type }

func (r recorder) UnpackAny(any *codectypes.Any, iface interface{}) error {
	if any != nil {
		r.seen[any.TypeUrl] = reflect.TypeOf(iface).Elem()
	}
	return nil
}

// visit walks a value, allocating one element per pointer and slice, and calls
// fn on each settable leaf with its protobuf path.
func visit(v reflect.Value, path []int32, fn func(reflect.Value, []int32)) {
	switch {
	case v.Type() == anyType || v.Kind() == reflect.String:
		fn(v, path)
	case v.Kind() == reflect.Pointer:
		if v.Type().Elem().Kind() == reflect.Struct && len(path) < 8 {
			v.Set(reflect.New(v.Type().Elem()))
			visit(v.Elem(), path, fn)
		}
	case v.Kind() == reflect.Slice && v.Type().Elem().Kind() != reflect.Uint8:
		v.Set(reflect.MakeSlice(v.Type(), 1, 1))
		visit(v.Index(0), path, fn)
	case v.Kind() == reflect.Struct:
		for i := 0; i < v.NumField(); i++ {
			n, ok := tagNumber(v.Type().Field(i).Tag.Get("protobuf"))
			if ok && v.Field(i).CanSet() {
				visit(v.Field(i), append(path[:len(path):len(path)], n), fn)
			}
		}
	}
}

func (s *Schema) addAnys(name string, ifaceNames map[reflect.Type]string) {
	msg := newMessage(name)
	paths := map[string][]int32{}
	visit(reflect.ValueOf(msg).Elem(), nil, func(v reflect.Value, path []int32) {
		if v.Type() == anyType {
			key := fmt.Sprint(path)
			paths[key] = path
			v.Set(reflect.ValueOf(&codectypes.Any{TypeUrl: key}))
		}
	})
	r := recorder{map[string]reflect.Type{}}
	must(codectypes.UnpackInterfaces(msg, r))
	for _, key := range sortedKeys(paths) {
		iface, ok := ifaceNames[r.seen[key]]
		if !ok {
			if r.seen[key] != nil { // Go would refuse every value
				panic(fmt.Sprintf("%s: interface %s is not registered", name, r.seen[key]))
			}
			s.markPacked(name, paths[key])
			continue
		}
		s.Messages[name].Anys = append(s.Messages[name].Anys, AnyPath{paths[key], iface})
	}
}

func signersOf(msg sdk.Msg) (out []sdk.AccAddress, panicked bool) {
	defer func() {
		if recover() != nil {
			panicked = true
		}
	}()
	return msg.GetSigners(), false
}

// addSigners learns which address fields GetSigners reads by filling every
// string with a distinct address, first as accounts and then as validators.
func (s *Schema) addSigners(name string) {
	if name == "eth.evm.v1.MsgEthereumTx" {
		return // recovered from the signature
	}
	for _, validator := range []bool{false, true} {
		msg := newMessage(name).(sdk.Msg)
		byAddr := map[string][]int32{}
		visit(reflect.ValueOf(msg).Elem(), nil, func(v reflect.Value, path []int32) {
			if v.Kind() != reflect.String {
				return
			}
			addr := bytes.Repeat([]byte{byte(len(byAddr) + 1)}, 20)
			byAddr[string(addr)] = path
			if validator {
				v.SetString(sdk.ValAddress(addr).String())
			} else {
				v.SetString(sdk.AccAddress(addr).String())
			}
		})
		signers, _ := signersOf(msg)
		for _, a := range signers {
			if path, ok := byAddr[string(a)]; ok {
				s.Messages[name].Signers = append(s.Messages[name].Signers, Signer{Path: path, Validator: validator})
			}
		}
	}
	bad := newMessage(name).(sdk.Msg)
	visit(reflect.ValueOf(bad).Elem(), nil, func(v reflect.Value, _ []int32) {
		if v.Kind() == reflect.String {
			v.SetString("bad")
		}
	})
	_, panics := signersOf(bad)
	for i := range s.Messages[name].Signers {
		s.Messages[name].Signers[i].Panics = panics
	}
}

func newMessage(name string) proto.Message {
	return reflect.New(proto.MessageType(name).Elem()).Interface().(proto.Message)
}

// queryRequests lists the request types of every linked Query service.
func queryRequests() []string {
	names := map[string]bool{}
	for _, zipped := range proto.AllFileDescriptors() {
		for _, service := range fileOf(zipped).Service {
			if service.GetName() != "Query" {
				continue
			}
			for _, method := range service.Method {
				name := strings.TrimPrefix(method.GetInputType(), ".")
				// The SDK links the service of its own tests, which no node serves.
				if proto.MessageType(name) != nil && !strings.HasPrefix(name, "testpb.") {
					names[name] = true
				}
			}
		}
	}
	return sortedKeys(names)
}

const msgInterface = "cosmos.base.v1beta1.Msg"

func buildSchema(reg codectypes.InterfaceRegistry) *Schema {
	s := &Schema{
		Interfaces: map[string][]string{},
		Codecs:     map[string]map[string]string{},
		Messages:   map[string]*Message{},
		wrappers:   map[reflect.Type]string{},
	}
	ifaceNames := map[reflect.Type]string{}
	names := reflect.ValueOf(reg).Elem().FieldByName("interfaceNames")
	names = reflect.NewAt(names.Type(), unsafe.Pointer(names.UnsafeAddr())).Elem()
	// One Go interface can have several names. They share implementations, so
	// take the first name to keep the output stable.
	types := names.Interface().(map[string]reflect.Type)
	for _, name := range sortedKeys(types) {
		if typ := types[name].Elem(); ifaceNames[typ] == "" {
			ifaceNames[typ] = name
		}
	}
	for _, iface := range reg.ListAllInterfaces() {
		urls := reg.ListImplementations(iface)
		sort.Strings(urls)
		s.Interfaces[iface] = urls
		for _, url := range urls {
			s.add(strings.TrimPrefix(url, "/"))
		}
	}
	for _, name := range []string{
		"cosmos.tx.v1beta1.TxRaw", "cosmos.crypto.multisig.v1beta1.MultiSignature",
		"google.protobuf.Any", "google.protobuf.Timestamp", "google.protobuf.Duration",
	} {
		s.add(name)
	}
	for _, name := range queryRequests() {
		s.add(name)
		s.addAnys(name, ifaceNames)
	}
	s.addAnys("cosmos.tx.v1beta1.TxBody", ifaceNames)
	s.addAnys("cosmos.tx.v1beta1.AuthInfo", ifaceNames)
	for _, urls := range s.Interfaces {
		for _, url := range urls {
			name := strings.TrimPrefix(url, "/")
			if s.Messages[name].Anys == nil && name != "cosmos.tx.v1beta1.Tx" {
				s.addAnys(name, ifaceNames)
			}
		}
	}
	for _, url := range s.Interfaces[msgInterface] {
		name := strings.TrimPrefix(url, "/")
		s.addSigners(name)
		if _, ok := newMessage(name).(legacyMsg); ok {
			s.Messages[name].Codec = codecOf(name)
		}
	}
	for prefix, cdc := range aminoCodecs {
		s.Codecs[prefix] = s.aminoNames(cdc)
	}
	return s
}
