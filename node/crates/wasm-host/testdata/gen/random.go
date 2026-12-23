package main

import (
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"maps"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// fuzzer builds random calls. Most are valid, so that they reach deep states.
type fuzzer struct {
	*recorder
	rng       *rand.Rand
	people    []sdk.AccAddress
	authority sdk.AccAddress
	hacks     []string
	reflects  []string // each owns the next, and the first person owns the first
	queue     string
	echo      string // answers with any bytes it is given
	codes     []uint64
	plain     bool // write only JSON that Go can decode
}

func pick[T any](f *fuzzer, options ...T) T { return options[f.rng.IntN(len(options))] }

func (f *fuzzer) chance(percent int) bool { return f.rng.IntN(100) < percent }

func random(r *recorder, seed uint64, count int, alice, bob, carol, authority sdk.AccAddress) {
	f := &fuzzer{recorder: r, rng: rand.New(rand.NewPCG(seed, 0)), people: []sdk.AccAddress{alice, bob, carol}, authority: authority}
	hackatom := r.store("x/wasm/testdata/hackatom.wasm.gzip", alice, nil)
	reflector := r.store("x/wasm/testdata/reflect.wasm", alice, nil)
	burner := r.store("x/wasm/testdata/burner.wasm", alice, nil)
	queue := r.store("lib/wasmvm/testdata/queue.wasm", alice, nil)
	echo := r.store("node/crates/wasm-host/testdata/echo.wasm", alice, nil)
	f.echo = r.instantiate("echo", echo, alice, obj{}, unibi(1_000_000), sdk.NewInt64Coin("uusd", 10_000))
	f.codes = []uint64{hackatom, hackatom, reflector, burner, queue, 77}
	f.queue = r.instantiate("queue", queue, alice, obj{})
	for i := range 4 {
		f.reflects = append(f.reflects, r.instantiate(fmt.Sprint("reflect ", i), reflector, alice, obj{}, unibi(1_000_000), sdk.NewInt64Coin("uusd", 10_000)))
	}
	for i := 1; i < len(f.reflects); i++ {
		r.execute("own the next reflect", f.reflects[i], alice, obj{"change_owner": obj{"owner": f.reflects[i-1]}})
	}
	for _, verifier := range append(f.reflects, alice.String()) {
		f.hacks = append(f.hacks, r.instantiate("hackatom", hackatom, alice, obj{"verifier": verifier, "beneficiary": bob.String()}, unibi(1_000)))
	}
	for i := range count {
		f.step(fmt.Sprint("random ", i))
	}
}

func (f *fuzzer) address() string {
	return pick(f, pick(f, f.people...).String(), pick(f, f.hacks...), pick(f, f.reflects...), f.queue, pick(f, "", "nibi1bad", f.authority.String(), f.people[0].String()))
}

func (f *fuzzer) coins() []obj {
	list := []obj{}
	for range pick(f, 0, 0, 1, 1, 1, 2, 3) {
		amount := pick(f, "1", "7", "30", "007", "+4")
		if f.chance(12) {
			amount = pick(f, "0", "-1", "-0", "1.5", "", "x", "99999999999999999999", "115792089237316195423570985008687907853269984665640564039457584007913129639936")
		}
		denom := pick(f, "unibi", "unibi", "uusd", "uusd", "none")
		if f.chance(4) {
			denom = pick(f, "", "!", "ab", "1abc", "UPPER/x")
		}
		list = append(list, obj{"denom": denom, "amount": amount})
	}
	return list
}

func (f *fuzzer) gas() any {
	if f.chance(65) {
		return nil
	}
	return f.rng.IntN(pick(f, 3_000, 90_000, 400_000, 100_000_000))
}

func (f *fuzzer) hackMsg() obj {
	return pick(f, obj{"release": obj{}}, obj{"release": obj{}}, obj{"release": obj{}}, obj{"panic": obj{}}, obj{"nope": 1},
		obj{"allocate_large_memory": obj{"pages": f.rng.IntN(600)}}, obj{"user_errors_in_api_calls": obj{}})
}

func (f *fuzzer) queueMsg() obj {
	return pick(f, obj{"enqueue": obj{"value": f.rng.IntN(2000) - 1000}}, obj{"enqueue": obj{"value": 5}}, obj{"dequeue": obj{}})
}

func (f *fuzzer) label() string {
	return pick(f, "label", "x <y> & z", "é ü", "", " x", "a\u00adb", "a\u3000b", "tab\tx", "\U0001F600", "\u0378")
}

// message is what a contract may send. The reflect contract at level can call
// the one at level + 1.
func (f *fuzzer) message(self string, level int) obj {
	wasmMsg := func(name string, body obj) obj { return obj{"wasm": obj{name: body}} }
	switch f.rng.IntN(18) {
	case 0, 1, 2:
		return execMsg(pick(f, f.hacks[level], f.hacks[level], pick(f, f.hacks...)), f.hackMsg(), f.coins())
	case 3, 4:
		return execMsg(f.queue, f.queueMsg(), f.coins())
	case 5, 6, 7:
		if level+1 < len(f.reflects) {
			return execMsg(f.reflects[level+1], f.reflectCall(level+1), f.coins())
		}
		return execMsg(f.address(), f.hackMsg(), f.coins())
	case 8:
		body := obj{
			"code_id": pick(f, f.codes...), "funds": f.coins(), "label": f.label(), "admin": pick(f, "", self, f.address()),
			"msg": js(pick(f, obj{"verifier": self, "beneficiary": f.address()}, obj{})),
		}
		if f.chance(50) {
			body["salt"] = []byte(pick(f, "a", "b", "", "a longer salt"))
			return wasmMsg("instantiate2", body)
		}
		return wasmMsg("instantiate", body)
	case 9:
		return wasmMsg("migrate", obj{"contract_addr": f.address(), "new_code_id": pick(f, f.codes...), "msg": js(f.migration())})
	case 10:
		return pick(f, wasmMsg("update_admin", obj{"contract_addr": f.address(), "admin": f.address()}), wasmMsg("clear_admin", obj{"contract_addr": f.address()}))
	case 11, 12:
		return obj{"bank": obj{"send": obj{"to_address": pick(f, f.people...).String(), "amount": f.coins()}}}
	case 13:
		return obj{"bank": obj{"burn": obj{"amount": f.coins()}}}
	case 16, 17:
		return f.rawMessage(self)
	case 14:
		send, err := (&bank.MsgSend{FromAddress: pick(f, self, self, f.address()), ToAddress: f.people[1].String(), Amount: sdk.Coins{unibi(int64(f.rng.IntN(4)))}}).Marshal()
		check(err)
		return obj{"stargate": obj{"type_url": pick(f, "/cosmos.bank.v1beta1.MsgSend", "/cosmos.bank.v1beta1.MsgSend", "/nope"), "value": send}}
	default:
		exec, err := (&wasm.MsgExecuteContract{Sender: pick(f, self, self, f.address()), Contract: f.queue, Msg: js(f.queueMsg())}).Marshal()
		check(err)
		return obj{"stargate": obj{"type_url": "/cosmwasm.wasm.v1.MsgExecuteContract", "value": exec}}
	}
}

func (f *fuzzer) reflectCall(level int) obj {
	msgs := []obj{}
	plain := f.chance(20)
	for range f.rng.IntN(5) {
		msg := f.message(f.reflects[level], level)
		if !plain {
			msg = sub(uint64(f.rng.IntN(6)), pick(f, "always", "always", "success", "error", "error", "never"), f.gas(), msg)
		}
		msgs = append(msgs, msg)
	}
	if plain {
		return reflectMsg(msgs...)
	}
	return reflectSub(msgs...)
}

func (f *fuzzer) migration() obj {
	return pick(f, obj{"payout": f.people[2].String()}, obj{"verifier": f.people[0].String()}, obj{"delete": f.rng.IntN(5)}, obj{"payout": f.people[2].String(), "delete": 3}, obj{})
}

func (f *fuzzer) chainQuery() obj {
	wasmQuery := func(name string, body obj) obj { return obj{"wasm": obj{name: body}} }
	return pick(f,
		wasmQuery("smart", obj{"contract_addr": f.address(), "msg": js(pick(f, obj{"verifier": obj{}}, obj{"owner": obj{}}, obj{"list": obj{}}, obj{"recurse": obj{"depth": f.rng.IntN(12), "work": f.rng.IntN(9)}}))}),
		wasmQuery("raw", obj{"contract_addr": f.address(), "key": []byte(pick(f, "config", "nope", ""))}),
		wasmQuery("contract_info", obj{"contract_addr": f.address()}),
		obj{"bank": obj{"balance": obj{"address": f.address(), "denom": pick(f, "unibi", "uusd", "none")}}},
		obj{"bank": obj{"all_balances": obj{"address": f.address()}}},
		obj{"stargate": obj{"path": "/nope", "data": []byte{}}},
	)
}

func (f *fuzzer) step(name string) {
	limit := gasLimit(50_000_000)
	if f.chance(35) {
		limit = gasLimit(uint64(f.rng.IntN(pick(f, 5_000, 80_000, 300_000, 1_500_000))) + 1)
	}
	first, person := f.people[0], pick(f, f.people...)
	gov := f.authority.String()
	switch f.rng.IntN(37) {
	case 29, 30, 31:
		f.execute(name+" typed echo", f.echo, person, f.hex(f.broken(f.typed(reflect.TypeFor[wvm.ContractResult](), true))), limit)
	case 32:
		msg := f.typed(reflect.TypeFor[wvm.WasmMsg](), false)
		f.execute(name+" typed echo", f.echo, person, f.hex(`{"ok":{"messages":[{"id":1,"reply_on":"error","msg":{"wasm":`+msg+`}}]}}`), limit)
	case 33, 34:
		f.sudo(name+" typed echo", f.echo, f.hex(f.broken(f.typed(reflect.TypeFor[wvm.QueryRequest](), true))))
	case 35:
		f.sudo(name+" typed echo", f.echo, f.hex(`{"wasm":`+f.typed(reflect.TypeFor[wvm.WasmQuery](), false)+`}`))
	case 36:
		f.encodeText(name+" typed encode", f.typed(reflect.TypeFor[wvm.CosmosMsg](), true))
	default:
		f.execute(name+" reflect", f.reflects[0], pick(f, first, first, first, first, first, person), f.reflectCall(0), limit)
	case 10, 11:
		f.query(name+" chain query", f.reflects[0], chainQuery(f.chainQuery()), limit)
	case 12:
		f.query(name+" reply", pick(f, f.reflects...), obj{"sub_msg_result": obj{"id": f.rng.IntN(6)}}, limit)
	case 13:
		f.query(name+" queue", f.queue, pick(f, obj{"list": obj{}}, obj{"sum": obj{}}, obj{"reducer": obj{}}, obj{"open_iterators": obj{"count": f.rng.IntN(30)}}), limit)
	case 14:
		f.query(name+" hackatom", pick(f, f.hacks...), pick(f, obj{"verifier": obj{}}, obj{"recurse": obj{"depth": f.rng.IntN(12), "work": f.rng.IntN(40)}}), limit)
	case 15:
		msg := &wasm.MsgInstantiateContract{Sender: person.String(), CodeID: pick(f, f.codes...), Label: f.label(), Msg: js(obj{"verifier": person.String(), "beneficiary": f.people[1].String()}), Admin: pick(f, "", f.address())}
		if f.chance(50) {
			msg.Funds = sdk.Coins{unibi(int64(f.rng.IntN(3)))}
		}
		f.msg(name+" instantiate", msg, nil, limit)
	case 16:
		f.msg(name+" migrate", &wasm.MsgMigrateContract{Sender: pick(f, first.String(), first.String(), person.String(), gov), Contract: f.address(), CodeID: pick(f, f.codes...), Msg: js(f.migration())}, nil, limit)
	case 17:
		admin := f.address()
		f.msg(name+" admin", pick[sdk.Msg](f,
			&wasm.MsgUpdateAdmin{Sender: first.String(), NewAdmin: admin, Contract: f.address()},
			&wasm.MsgUpdateContractLabel{Sender: pick(f, first, person).String(), NewLabel: f.label(), Contract: f.address()},
			&wasm.MsgClearAdmin{Sender: person.String(), Contract: f.address()},
		), nil, limit)
	case 18:
		ids := []uint64{pick(f, f.codes...)}
		f.msg(name+" pin", pick[sdk.Msg](f, &wasm.MsgPinCodes{Authority: gov, CodeIDs: ids}, &wasm.MsgUnpinCodes{Authority: gov, CodeIDs: ids}), nil, limit)
	case 20, 21, 22, 23:
		f.execute(name+" echo", f.echo, person, f.hex(f.answer()), limit)
	case 24:
		answer := pick(f, obj{"ok": []byte("data")}, obj{"ok": []byte{}, "error": "both"}, obj{"error": "bad"})
		f.query(name+" echo", f.echo, f.hex(f.text(answer)), limit)
	case 25, 26:
		f.plain = true
		f.sudo(name+" echo", f.echo, f.hex(f.text(f.chainQuery())))
		f.plain = false
	case 27, 28:
		f.encode(name + " encode")
	case 19:
		f.sudo(name+" sudo", pick(f, f.hacks...), obj{"steal_funds": obj{"recipient": person.String(), "amount": f.coins()}})
	}
}

// broken damages JSON at times, so that it may no longer parse.
func (f *fuzzer) broken(text string) string {
	if !f.chance(20) {
		return text
	}
	at := f.rng.IntN(len(text) + 1)
	return text[:at] + pick(f, "", "", "}", ",", `"`, `\\`, "x", "0", " ", "\x01", "\xff") + text[min(at+f.rng.IntN(3), len(text)):]
}

func (f *fuzzer) hex(text string) string { return hex.EncodeToString([]byte(text)) }

// answer is a contract's response in the odd JSON that Go accepts, and at
// times in JSON that it refuses.
func (f *fuzzer) answer() string {
	if f.chance(5) {
		return fmt.Sprintf(`{%s:%s}`, f.key("error"), f.str("failed"))
	}
	attributes := func() []obj {
		list := []obj{}
		for range f.rng.IntN(4) {
			list = append(list, obj{"key": pick(f, "a", "b", " a ", "z", "", "_c"), "value": pick(f, "1", " 2 ", "<x>", "y", "long value")})
		}
		return list
	}
	messages := []obj{}
	for range f.rng.IntN(4) {
		msg := f.message(f.echo, len(f.reflects)-1)
		for f.chance(15) { // several kinds in one message
			for kind, body := range pick(f, f.message(f.echo, len(f.reflects)-1), obj{"custom": nil}, obj{"custom": obj{"a": 1}}, obj{"bank": obj{"burn": obj{"amount": coins("2", "uusd")}}}) {
				msg[kind] = body
			}
		}
		// This node still runs the burn of a refused custom message, which
		// x/wasm no longer does once XHost wraps the handlers.
		if bankMsg, ok := msg["bank"].(obj); ok && bankMsg["burn"] != nil {
			delete(msg, "custom")
		}
		messages = append(messages, sub(uint64(f.rng.IntN(9)), pick(f, "always", "success", "error", "never"), f.gas(), msg))
	}
	response := obj{"messages": messages, "attributes": attributes(), "events": []obj{}}
	if f.chance(40) {
		response["events"] = []obj{{"type": pick(f, "custom", " ev ", "x", "abc"), "attributes": attributes()}}
	}
	if f.chance(60) {
		response["data"] = []byte(pick(f, "", "d", "data", "\xff\x00"))
	}
	return fmt.Sprintf(`{%s:%s}`, f.key("ok"), f.text(response))
}

// key writes a field name in a spelling that Go matches.
func (f *fuzzer) key(name string) string {
	if f.chance(92) {
		return fmt.Sprintf("%q", name)
	}
	return `"` + pick(f,
		strings.ToUpper(name),
		strings.ToUpper(name[:1])+name[1:],
		strings.Replace(name, "s", "\u017f", 1),
		strings.Replace(name, "k", "\u212a", 1),
		fmt.Sprintf(`\u%04x`, name[0])+name[1:],
	) + `"`
}

func (f *fuzzer) str(text string) string {
	quoted := string(js(text))
	if f.chance(96) {
		return quoted
	}
	return quoted[:len(quoted)-1] + pick(f, `\ud800`, `\ud83d\ude00`, `\ude00\ud83d`, `\ud800\u0041`, "\xff", "\xe2\x82", `\/`, `\u0041`, "é") + `"`
}

func (f *fuzzer) bytes(data []byte) string {
	text := base64.StdEncoding.EncodeToString(data)
	if f.chance(92) {
		return `"` + text + `"`
	}
	numbers := make([]string, len(data))
	for i, b := range data {
		numbers[i] = fmt.Sprint(b)
	}
	options := []string{`[` + strings.Join(numbers, " , ") + `]`, `"` + strings.Join(strings.SplitAfterN(text, "", 3), `\n`) + `"`}
	if strings.HasSuffix(text, "=") {
		last := strings.IndexByte(text, '=') - 1
		// Set a bit after the last byte.
		options = append(options, `"`+text[:last]+string(rune(text[last]+1))+text[last+1:]+`"`)
	}
	if !f.plain {
		options = append(options, `"`+strings.TrimRight(text, "=")+`"`, `"*"`, `[256]`, `[-1]`)
	}
	return pick(f, options...)
}

// text writes a value with repeated keys, odd spelling and wrong types.
func (f *fuzzer) text(value any) string {
	list := func(items []string) string { return "[" + strings.Join(items, pick(f, ",", " , ")) + "]" }
	switch value := value.(type) {
	case obj:
		fields := []string{}
		add := func(name, text string) { fields = append(fields, f.key(name)+":"+text) }
		for _, name := range slices.Sorted(maps.Keys(value)) {
			if f.chance(3) {
				add(name, pick(f, f.text(value[name]), f.text(value[name]), "null"))
			}
			text := f.text(value[name])
			if !f.plain && f.chance(1) {
				text = pick(f, "null", "5", `"x"`, "[]", "{}", "true")
			}
			add(name, text)
		}
		if f.chance(3) {
			fields = append(fields, pick(f, `"later":[{"a":["]","\\"]}]`, `"":null`, `"other": -1.5e3 `))
		}
		return "{" + strings.Join(fields, ",") + "}"
	case []obj:
		items := []string{}
		for _, item := range value {
			items = append(items, f.text(item))
		}
		return list(items)
	case []byte:
		return f.bytes(value)
	case string:
		return f.str(value)
	case int, uint64:
		if !f.plain && f.chance(1) {
			return pick(f, "1.0", "1e1", "-1", `"1"`, "-0", "18446744073709551616")
		}
	}
	return string(js(value))
}

// encode records how one message becomes a message of another module.
func (f *fuzzer) encode(name string) {
	weight := func() string {
		return pick(f, "0.5", "1", "01.250", ".5", "-.5", "+1", "--1", "-+2.5", "1.", "", "-", "+", "1.2.3", "0.1234567890123456789", "1e3", strings.Repeat("9", 60), strings.Repeat("9", 78))
	}
	vote := func() any { return pick(f, "yes", "no", "abstain", "no_with_veto") }
	coin := func() obj {
		if list := f.coins(); len(list) > 0 {
			return list[0]
		}
		return obj{}
	}
	validator := sdk.ValAddress(f.people[0]).String()
	msg := pick(f,
		obj{"gov": obj{"vote_weighted": obj{"proposal_id": 7, "options": []obj{{"option": vote(), "weight": weight()}, {"option": vote(), "weight": weight()}}}}},
		obj{"gov": obj{"vote_weighted": obj{"proposal_id": 7, "options": []obj{{"option": vote(), "weight": weight()}}}}},
		obj{"gov": obj{"vote": obj{"proposal_id": f.rng.IntN(3), "vote": vote()}}},
		obj{"gov": obj{"vote": obj{"proposal_id": 1, "vote": nil}}},
		obj{"gov": obj{"vote": obj{"proposal_id": 1}}},
		obj{"staking": obj{pick(f, "delegate", "undelegate"): obj{"validator": validator, "amount": coin()}}},
		obj{"staking": obj{"redelegate": obj{"src_validator": validator, "dst_validator": "x", "amount": coin()}}},
		obj{"distribution": obj{"set_withdraw_address": obj{"address": f.address()}}},
		obj{"distribution": obj{"withdraw_delegator_reward": obj{"validator": validator}}},
		obj{"distribution": obj{"fund_community_pool": obj{"amount": f.coins()}}},
		obj{"bank": obj{"send": obj{"to_address": f.address(), "amount": f.coins()}}},
		obj{pick(f, "gov", "staking", "distribution", "bank", "wasm"): obj{}},
	)
	f.encodeText(name, f.text(msg))
}

func (f *fuzzer) encodeText(name, msg string) {
	s := step{Name: name, Kind: "encode", Signer: f.echo, Value: []byte(msg)}
	f.run(s, func(ctx sdk.Context) ([]byte, []sdk.Event, error) {
		var parsed wvm.CosmosMsg
		if err := json.Unmarshal(s.Value, &parsed); err != nil {
			return nil, nil, err
		}
		msgs, err := keeper.DefaultEncoders(f.app.AppCodec(), nil).Encode(ctx, sdk.MustAccAddressFromBech32(f.echo), "", parsed)
		if err != nil || len(msgs) == 0 {
			return nil, nil, err
		}
		data, err := f.app.AppCodec().Marshal(msgs[0].(codec.ProtoMarshaler))
		return append([]byte(sdk.MsgTypeURL(msgs[0])+"\n"), data...), nil, err
	})
}

// field writes one length-delimited protobuf field.
func field(number int, data string) string {
	key := binary.AppendUvarint(nil, uint64(number)<<3|2)
	return string(binary.AppendUvarint(key, uint64(len(data)))) + data
}

// rawMessage writes protobuf by hand, with text that Go's own types would not
// produce: amounts in other bases, invalid UTF-8 and odd source references.
func (f *fuzzer) rawMessage(self string) obj {
	funds := func(number int) string {
		if f.chance(40) {
			return ""
		}
		amount := pick(f, "1", "2", "010", "0x10", "0b11", "1_0", "+3", "-1", "0", "09", "1.0", "1__0", "x")
		return field(number, field(1, pick(f, "unibi", "unibi", "uusd", "!"))+field(2, amount))
	}
	label := pick(f, "label", "label", f.label(), "a\xff", "\xff", strings.Repeat("a", 129), strings.Repeat("\u00e9", 64))
	init := string(js(obj{"verifier": self, "beneficiary": f.people[1].String()}))
	if f.chance(60) {
		value := field(1, self) + field(2, pick(f, "", "", self, "\xff", "nope")) +
			"\x18" + string(rune(f.codes[0])) + field(4, label) + field(5, pick(f, init, init, "{", "")) + funds(6)
		return obj{"stargate": obj{"type_url": "/cosmwasm.wasm.v1.MsgInstantiateContract", "value": []byte(value)}}
	}
	source := pick(f, "", "https://a.b/c", "https://a.b/c?d=%zz", "/path", "*", "x:y", "http://u:p@h:80/", "http://[::1]:1/", "http://[::1/", "a/b", ":x", "http://h:x/", "/%zz", "/%41", "http://a b/", "/\n", "1a:/x", "http://h%41/", "http://h%c3%a9/", "//h/p", "http:///p", "h\xff:/", "/\xff")
	builder := pick(f, "", "cosmwasm/optimizer:0.16.0", "a", "localhost:5000/a__b", "a.b/c-d:T_1", "A.b/c", "Upper", "up/Per", "a:", "a//b", "-a", "a_", "a___b", "a---b", "a@sha256:1", "a@sha256:"+strings.Repeat("a", 64), strings.Repeat("a", 64), "a b", "[::1]:5000/a", "a:80/b", "a:b/c", "a.b:x/c", strings.Repeat("a", 247), strings.Repeat("a", 246))
	value := field(1, self) + field(3, pick(f, "x", "x", "")) + field(7, label) + field(8, pick(f, init, init, "{")) + funds(9)
	if f.chance(80) {
		value += field(10, source) + field(11, builder) + field(12, pick(f, "", "hash", "hash"))
	}
	return obj{"stargate": obj{"type_url": "/cosmwasm.wasm.v1.MsgStoreAndInstantiateContract", "value": []byte(value)}}
}

// typed writes JSON for a Go type, with fields that the type does not have but
// others do. If wrong, one place holds a value that Go refuses.
func (f *fuzzer) typed(t reflect.Type, wrong bool) string {
	if t.Kind() == reflect.Pointer {
		return f.typed(t.Elem(), wrong)
	}
	var good, bad []string
	switch t.Kind() {
	case reflect.Struct:
		if wrong && (t.NumField() == 0 || f.chance(20)) {
			return pick(f, "5", `"x"`, "[]", "true")
		}
		return f.typedStruct(t, wrong)
	case reflect.Slice:
		if t.Elem().Kind() == reflect.Uint8 {
			good = []string{`"e30="`, `""`, "[123,125]"}
			bad = []string{"5", "true", "{}", `"*"`, `"AAAAA"`, "[256]", `[1,"x"]`}
			break
		}
		if wrong && f.chance(30) {
			return pick(f, "5", `"x"`, "{}", "true")
		}
		items := []string{}
		for range f.rng.IntN(3) {
			items = append(items, f.typed(t.Elem(), false))
		}
		if wrong {
			items = slices.Insert(items, f.rng.IntN(len(items)+1), f.typed(t.Elem(), true))
		}
		return "[" + strings.Join(items, ",") + "]"
	case reflect.String:
		good = []string{f.str(f.address()), `"unibi"`, `"1"`}
		bad = []string{"5", "-1.5e3", "true", "[]", "{}"}
	case reflect.Bool:
		good, bad = []string{"true", "false"}, []string{"1", `"true"`, "[]", "{}"}
	case reflect.Int: // the types that Go reads from a name
		good = []string{`"never"`}
		if t == reflect.TypeOf(wvm.Yes) {
			good = []string{`"yes"`}
		}
		bad = []string{`"nope"`, "null", "5", "[]"}
	default:
		good = []string{"0", "1", "2", "3"}
		bad = []string{"-1", "1.0", "1e1", "18446744073709551616", `"1"`, "true", "[]", "{}"}
	}
	if wrong {
		return pick(f, bad...)
	}
	return pick(f, good...)
}

func (f *fuzzer) typedStruct(t reflect.Type, wrong bool) string {
	fields, options := []reflect.StructField{}, 0
	for i := range t.NumField() {
		field := t.Field(i)
		if field.Type == reflect.TypeFor[json.RawMessage]() {
			continue // any JSON is right
		}
		if field.Type.Kind() == reflect.Pointer {
			options++
		}
		fields = append(fields, field)
	}
	if options == len(fields) && options > 1 { // a Rust enum
		fields = []reflect.StructField{pick(f, fields...)}
	}
	names := map[string]bool{}
	for i := range t.NumField() {
		name, _, _ := strings.Cut(t.Field(i).Tag.Get("json"), ",")
		names[name] = true
	}
	out, bad := []string{}, f.rng.IntN(max(len(fields), 1))
	for i, field := range fields {
		name, options, _ := strings.Cut(field.Tag.Get("json"), ",")
		text := f.typed(field.Type, wrong && i == bad)
		if strings.HasPrefix(options, "string") { // a number in a string
			text = pick(f, `"7"`, `"07"`, `"null"`, "null")
			if wrong && i == bad {
				text = pick(f, "7", `"+7"`, `"-1"`, `"x"`, `""`, `"18446744073709551616"`, "true", "{}")
			}
		}
		out = append(out, f.key(name)+":"+text)
	}
	if other := pick(f, "admin", "salt", "amount", "validator", "denom", "address", "funds", "ibc_port"); !names[other] && f.chance(50) {
		out = slices.Insert(out, f.rng.IntN(len(out)+1), fmt.Sprintf("%q:%s", other, pick(f, "5", `"x"`, "[]", "{}", "null", "true")))
	}
	return "{" + strings.Join(out, ",") + "}"
}
