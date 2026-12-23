// Command gen records what x/wasm does with real contracts, for the Rust host
// to repeat. Run it from the repository root:
//
//	go run ./node/crates/wasm-host/testdata/gen > node/crates/wasm-host/testdata/vectors.jsonl
//	go run ./node/crates/wasm-host/testdata/gen -seed 1 -count 250 > node/crates/wasm-host/testdata/random.jsonl
//
// Without a seed it records chosen calls, and with one, random calls.
//
// The first line holds the starting records. Every other line is one call with
// its result, events, gas and changed records.
package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"flag"
	"fmt"
	"math/big"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	gov "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

type obj = map[string]any

type record struct {
	Store string  `json:"store"`
	Key   []byte  `json:"key"`
	Value *[]byte `json:"value"` // null deletes the record
}

type header struct {
	ChainID   string   `json:"chain_id"`
	Authority string   `json:"authority"`
	Records   []record `json:"records"`
}

type event struct {
	Kind       string      `json:"kind"`
	Attributes [][2]string `json:"attributes"`
}

type step struct {
	Name     string  `json:"name"`
	Height   uint64  `json:"height"`
	Time     int64   `json:"time"`
	TxIndex  *uint32 `json:"tx_index"`
	BlockGas uint64  `json:"block_gas"`
	GasLimit uint64  `json:"gas_limit"`
	Kind     string  `json:"kind"` // msg, sudo or query
	Signer   string  `json:"signer"`
	TypeURL  string  `json:"type_url"`
	Value    []byte  `json:"value"` // message, or JSON for sudo and query
	CodeFile string  `json:"code_file"`

	Data      []byte   `json:"data"`
	Codespace string   `json:"codespace"`
	Code      uint32   `json:"code"`
	Log       string   `json:"log"`
	GasUsed   uint64   `json:"gas_used"`
	Events    []event  `json:"events"`
	Writes    []record `json:"writes"`
}

var stores = []string{"acc", "bank", "wasm"}

type recorder struct {
	app   *app.NibiruApp
	ctx   sdk.Context
	known [][]byte // addresses whose genesis records are kept
	state map[string][]byte
	out   *json.Encoder
	txs   uint32
}

func check(err error) {
	if err != nil {
		panic(err)
	}
}

func js(v any) []byte {
	bz, err := json.Marshal(v)
	check(err)
	return bz
}

func (r *recorder) dump() map[string][]byte {
	state := map[string][]byte{}
	ctx := r.ctx.WithGasMeter(sdk.NewInfiniteGasMeter())
	for _, name := range stores {
		iter := ctx.KVStore(r.app.UnsafeFindStoreKey(name)).Iterator(nil, nil)
		for ; iter.Valid(); iter.Next() {
			state[name+"\x00"+string(iter.Key())] = bytes.Clone(iter.Value())
		}
		check(iter.Close())
	}
	return state
}

// diff returns the records that differ and makes state the new baseline.
func (r *recorder) diff() []record {
	next := r.dump()
	changes := []record{}
	add := func(id string, value *[]byte) {
		store, key, _ := strings.Cut(id, "\x00")
		changes = append(changes, record{store, []byte(key), value})
	}
	for id, value := range next {
		if old, ok := r.state[id]; !ok || !bytes.Equal(old, value) {
			add(id, &value)
		}
	}
	for id := range r.state {
		if _, ok := next[id]; !ok {
			add(id, nil)
		}
	}
	slices.SortFunc(changes, func(a, b record) int {
		if c := strings.Compare(a.Store, b.Store); c != 0 {
			return c
		}
		return bytes.Compare(a.Key, b.Key)
	})
	r.state = next
	return changes
}

// keep drops genesis records of random test accounts.
func (r *recorder) keep(rec record) bool {
	personal := rec.Store == "acc" && (rec.Key[0] == 1 || bytes.HasPrefix(rec.Key, []byte("accountNumber"))) ||
		rec.Store == "bank" && (rec.Key[0] == 2 || rec.Key[0] == 3)
	return !personal || slices.ContainsFunc(r.known, func(addr []byte) bool {
		return bytes.Contains(rec.Key, addr) || bytes.Equal(*rec.Value, addr)
	})
}

func (r *recorder) run(s step, call func(sdk.Context) ([]byte, []sdk.Event, error)) []byte {
	if s.GasLimit == 0 {
		s.GasLimit = 50_000_000
	}
	r.ctx = r.ctx.WithBlockHeight(r.ctx.BlockHeight() + 1).WithBlockTime(r.ctx.BlockTime().Add(time.Second))
	s.Height, s.Time = uint64(r.ctx.BlockHeight()), r.ctx.BlockTime().UnixNano()
	s.BlockGas = uint64(r.txs) * 1000
	blockGas := sdk.NewInfiniteGasMeter()
	blockGas.ConsumeGas(s.BlockGas, "earlier transactions")
	meter := sdk.NewGasMeter(s.GasLimit)
	ctx, commit := r.ctx.WithGasMeter(meter).WithBlockGasMeter(blockGas).CacheContext()
	if s.Kind == "msg" {
		index := r.txs % 7
		s.TxIndex = &index
		ctx = wasm.WithTXCounter(ctx, index)
	}
	r.txs++

	var events []sdk.Event
	err := func() (err error) {
		defer func() {
			switch p := recover().(type) {
			case nil:
			case storetypes.ErrorOutOfGas:
				err = sdkerrors.ErrOutOfGas
			default:
				err = sdkerrors.ErrPanic.Wrap(fmt.Sprint(p))
			}
		}()
		s.Data, events, err = call(ctx)
		return err
	}()
	s.GasUsed = meter.GasConsumed()
	s.Events = []event{}
	if err == nil {
		if s.Kind != "query" {
			commit()
		}
		for _, e := range events {
			out := event{Kind: e.Type, Attributes: [][2]string{}}
			for _, a := range e.Attributes {
				out.Attributes = append(out.Attributes, [2]string{a.Key, a.Value})
			}
			s.Events = append(s.Events, out)
		}
	} else {
		s.Codespace, s.Code, _ = sdkioerrors.ABCIInfo(err, false)
		s.Log, s.Data = err.Error(), nil
	}
	s.Writes = r.diff()
	fmt.Fprintf(os.Stderr, "%-44s gas %9d  %s\n", s.Name, s.GasUsed, s.Log)
	check(r.out.Encode(s))
	return s.Data
}

type option func(*step)

func gasLimit(limit uint64) option { return func(s *step) { s.GasLimit = limit } }

func (r *recorder) msg(name string, msg sdk.Msg, res codec.ProtoMarshaler, options ...option) {
	s := step{Name: name, Kind: "msg", TypeURL: sdk.MsgTypeURL(msg), Signer: msg.GetSigners()[0].String()}
	for _, o := range options {
		o(&s)
	}
	recorded := msg
	if store, ok := msg.(*wasm.MsgStoreCode); ok && s.CodeFile != "" { // the code stays in its file
		small := *store
		small.WASMByteCode = nil
		recorded = &small
	}
	bz, err := r.app.AppCodec().Marshal(recorded.(codec.ProtoMarshaler))
	check(err)
	s.Value = bz
	data := r.run(s, func(ctx sdk.Context) ([]byte, []sdk.Event, error) {
		result, err := r.app.MsgServiceRouter().Handler(msg)(ctx, msg)
		if err != nil {
			return nil, nil, err
		}
		events := make([]sdk.Event, len(result.Events))
		for i, e := range result.Events {
			events[i] = sdk.Event(e)
		}
		return result.Data, events, nil
	})
	if res != nil {
		check(res.Unmarshal(data))
	}
}

func (r *recorder) store(file string, sender sdk.AccAddress, access *wasm.AccessConfig) uint64 {
	code, err := os.ReadFile(file)
	check(err)
	var res wasm.MsgStoreCodeResponse
	r.msg("store "+file, &wasm.MsgStoreCode{
		Sender: sender.String(), WASMByteCode: code, InstantiatePermission: access,
	}, &res, func(s *step) { s.CodeFile = file })
	return res.CodeID
}

func (r *recorder) instantiate(name string, code uint64, sender sdk.AccAddress, msg any, funds ...sdk.Coin) string {
	var res wasm.MsgInstantiateContractResponse
	r.msg(name, &wasm.MsgInstantiateContract{
		Sender: sender.String(), Admin: sender.String(), CodeID: code, Label: name, Msg: js(msg), Funds: funds,
	}, &res)
	return res.Address
}

func (r *recorder) execute(name, contract string, sender sdk.AccAddress, msg any, options ...option) {
	r.msg(name, &wasm.MsgExecuteContract{Sender: sender.String(), Contract: contract, Msg: js(msg)}, nil, options...)
}

func (r *recorder) sudo(name, contract string, msg any) {
	s := step{Name: name, Kind: "sudo", Signer: contract, Value: js(msg)}
	r.run(s, func(ctx sdk.Context) ([]byte, []sdk.Event, error) {
		data, err := r.app.WasmKeeper.Sudo(ctx, sdk.MustAccAddressFromBech32(contract), s.Value)
		return data, ctx.EventManager().Events(), err
	})
}

func (r *recorder) query(name, contract string, msg any, options ...option) {
	s := step{Name: name, Kind: "query", Signer: contract, Value: js(msg)}
	for _, o := range options {
		o(&s)
	}
	r.run(s, func(ctx sdk.Context) ([]byte, []sdk.Event, error) {
		data, err := r.app.WasmKeeper.QuerySmart(ctx, sdk.MustAccAddressFromBech32(contract), s.Value)
		return data, nil, err
	})
}

func account(b byte) sdk.AccAddress { return bytes.Repeat([]byte{b}, 20) }

func unibi(n int64) sdk.Coin { return sdk.NewInt64Coin("unibi", n) }

func coins(n string, denom string) []obj { return []obj{{"denom": denom, "amount": n}} }

// Contract messages, as a contract returns them.

func execMsg(contract string, msg any, funds []obj) obj {
	if funds == nil {
		funds = []obj{}
	}
	return obj{"wasm": obj{"execute": obj{"contract_addr": contract, "msg": js(msg), "funds": funds}}}
}

func sub(id uint64, replyOn string, gas any, msg obj) obj {
	return obj{"id": id, "msg": msg, "gas_limit": gas, "reply_on": replyOn}
}

func reflectSub(subs ...obj) obj { return obj{"reflect_sub_msg": obj{"msgs": subs}} }
func reflectMsg(msgs ...obj) obj { return obj{"reflect_msg": obj{"msgs": msgs}} }
func chainQuery(q obj) obj       { return obj{"chain": obj{"request": q}} }

func main() {
	seed := flag.Uint64("seed", 0, "record random calls from this seed")
	count := flag.Int("count", 250, "number of random calls")
	flag.Parse()
	nibiru, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	stdout := bufio.NewWriterSize(os.Stdout, 1<<20)
	r := &recorder{app: nibiru, out: json.NewEncoder(stdout)}
	r.out.SetEscapeHTML(false)
	r.ctx = ctx.WithBlockTime(time.Unix(1_800_000_000, 0).UTC()).WithBlockHeight(10).WithChainID("nibiru-vectors-1")

	alice, bob, carol := account(1), account(2), account(3)
	authority := auth.NewModuleAddress(gov.ModuleName)
	r.known = [][]byte{alice, bob, authority, auth.NewModuleAddress(wasm.ModuleName)}
	for _, addr := range []sdk.AccAddress{alice, bob} {
		check(testapp.FundAccount(nibiru.BankKeeper, r.ctx, addr, sdk.NewCoins(unibi(1_000_000_000), sdk.NewInt64Coin("uusd", 1_000_000))))
	}
	r.state = map[string][]byte{}
	genesis := r.diff()
	genesis = slices.DeleteFunc(genesis, func(rec record) bool { return !r.keep(rec) })
	check(r.out.Encode(header{r.ctx.ChainID(), authority.String(), genesis}))

	if *seed == 0 {
		chosen(r, alice, bob, carol, authority)
	} else {
		random(r, *seed, *count, alice, bob, carol, authority)
	}
	check(stdout.Flush())
}

func chosen(r *recorder, alice, bob, carol, authority sdk.AccAddress) {
	const data = "x/wasm/testdata/"
	hackatom := r.store(data+"hackatom.wasm.gzip", alice, nil)
	reflect := r.store(data+"reflect.wasm", alice, nil)
	burner := r.store(data+"burner.wasm", alice, nil)
	cyberpunk := r.store(data+"cyberpunk.wasm", bob, nil)
	queue := r.store("lib/wasmvm/testdata/queue.wasm", bob, nil)
	group := r.store("app/upgrades/testdata/cw4_group.wasm", bob, nil)
	multisig := r.store("app/upgrades/testdata/cw3_flex_multisig_v2_1_0.wasm.gz", bob, nil)
	extRaw := r.store("app/testdata/ext_raw_fixture.wasm", bob, nil)
	private := r.store(data+"hackatom.wasm", alice, &wasm.AccessConfig{Permission: wasm.AccessTypeAnyOfAddresses, Addresses: []string{alice.String()}})

	hackInit := obj{"verifier": alice.String(), "beneficiary": bob.String()}
	hack := r.instantiate("hackatom", hackatom, alice, hackInit, unibi(50_000))
	r.instantiate("private code, wrong creator", private, bob, hackInit)
	r.instantiate("unknown code", 99, bob, hackInit)
	r.instantiate("bad init message", hackatom, alice, obj{"verifier": "x"})
	r.instantiate("too few funds", hackatom, bob, hackInit, unibi(5_000_000_000))
	r.instantiate("unsorted funds", hackatom, bob, hackInit, sdk.NewInt64Coin("uusd", 1), unibi(1))

	r.query("hackatom verifier", hack, obj{"verifier": obj{}})
	r.query("hackatom other balance", hack, obj{"other_balance": obj{"address": alice.String()}})
	for depth := range 4 {
		r.query(fmt.Sprint("hackatom recurse ", depth), hack, obj{"recurse": obj{"depth": depth, "work": 5}})
	}
	r.query("hackatom recurse past the stack limit", hack, obj{"recurse": obj{"depth": 12, "work": 0}})
	r.query("hackatom recurse out of gas", hack, obj{"recurse": obj{"depth": 5, "work": 50}}, gasLimit(300_000))
	r.query("hackatom unknown query", hack, obj{"nope": obj{}})

	r.execute("hackatom release, wrong caller", hack, bob, obj{"release": obj{}})
	r.execute("hackatom release", hack, alice, obj{"release": obj{}})
	r.execute("hackatom user errors in API calls", hack, alice, obj{"user_errors_in_api_calls": obj{}})
	r.execute("hackatom panic", hack, alice, obj{"panic": obj{}})
	r.execute("hackatom large memory", hack, alice, obj{"allocate_large_memory": obj{"pages": 1000}})
	for _, loop := range []string{"cpu_loop", "storage_loop", "memory_loop", "message_loop"} {
		r.execute("hackatom "+loop, hack, alice, obj{loop: obj{}}, gasLimit(400_000))
	}
	for limit := uint64(60_000); limit < 66_500; limit += 500 {
		r.execute(fmt.Sprint("hackatom release with gas ", limit), hack, alice, obj{"release": obj{}}, gasLimit(limit))
	}
	r.sudo("hackatom sudo", hack, obj{"steal_funds": obj{"recipient": carol.String(), "amount": coins("0", "unibi")}})
	r.sudo("hackatom bad sudo", hack, obj{"nope": obj{}})

	// The environment, byte for byte.
	cyber := r.instantiate("cyberpunk", cyberpunk, bob, obj{})
	r.execute("cyberpunk mirror env", cyber, bob, obj{"mirror_env": obj{}})
	r.query("cyberpunk mirror env", cyber, obj{"mirror_env": obj{}})
	r.execute("cyberpunk unreachable", cyber, bob, obj{"unreachable": obj{}})

	// Iterators.
	q := r.instantiate("queue", queue, bob, obj{})
	r.query("queue empty list", q, obj{"list": obj{}})
	for i := range 9 {
		r.execute(fmt.Sprint("enqueue ", i), q, bob, obj{"enqueue": obj{"value": i * 3}})
	}
	r.execute("dequeue", q, bob, obj{"dequeue": obj{}})
	for _, name := range []string{"count", "sum", "reducer", "list"} {
		r.query("queue "+name, q, obj{name: obj{}})
	}
	r.query("queue open iterators", q, obj{"open_iterators": obj{"count": 20}})
	r.query("queue reducer out of gas", q, obj{"reducer": obj{}}, gasLimit(70_000))

	// Sub-messages and replies.
	ref := r.instantiate("reflect <&>", reflect, alice, obj{}, unibi(100_000), sdk.NewInt64Coin("uusd", 500))
	hack2 := r.instantiate("hackatom of reflect", hackatom, alice, obj{"verifier": ref, "beneficiary": bob.String()}, unibi(777))
	r.query("reflect owner", ref, obj{"owner": obj{}})
	release := obj{"release": obj{}}
	for i, on := range []string{"always", "success", "error", "never"} {
		id := uint64(i * 10)
		r.execute("sub ok, reply "+on, ref, alice, reflectSub(sub(id, on, nil, execMsg(hack2, release, coins("5", "unibi")))))
		r.query("result ok, reply "+on, ref, obj{"sub_msg_result": obj{"id": id}})
		r.execute("sub fails, reply "+on, ref, alice, reflectSub(sub(id+1, on, nil, execMsg(hack, release, coins("5", "unibi")))))
		r.query("result fails, reply "+on, ref, obj{"sub_msg_result": obj{"id": id + 1}})
		r.execute("sub out of its gas, reply "+on, ref, alice, reflectSub(sub(id+2, on, 90_000, execMsg(hack2, obj{"cpu_loop": obj{}}, nil))))
		r.query("result out of its gas, reply "+on, ref, obj{"sub_msg_result": obj{"id": id + 2}})
	}
	r.execute("sub within its gas", ref, alice, reflectSub(sub(50, "always", 400_000, execMsg(hack2, release, nil))))
	r.execute("sub with a gas limit above the rest", ref, alice, reflectSub(sub(51, "always", 90_000_000, execMsg(hack2, obj{"cpu_loop": obj{}}, nil))), gasLimit(500_000))
	r.execute("several subs, one reverted", ref, alice, reflectSub(
		sub(60, "always", nil, execMsg(hack2, release, coins("7", "unibi"))),
		sub(61, "error", nil, execMsg(hack, release, coins("9", "unibi"))),
		sub(62, "always", nil, execMsg(ref, reflectSub(), nil)),
		sub(63, "never", nil, execMsg(q, obj{"enqueue": obj{"value": 1000}}, nil)),
	))

	// Reflect only obeys its owner, so make a second one that the first owns.
	ref2 := r.instantiate("second reflect", reflect, alice, obj{}, unibi(3_000))
	r.execute("reflect change owner", ref2, alice, obj{"change_owner": obj{"owner": ref}})
	r.execute("nested sub-messages", ref, alice, reflectSub(
		sub(70, "always", nil, execMsg(ref2, reflectSub(
			sub(71, "always", nil, execMsg(q, obj{"enqueue": obj{"value": 5}}, nil)),
			sub(72, "error", nil, execMsg(hack, release, nil)),
		), coins("11", "unibi"))),
	))
	r.execute("nested failure reverts the inner success", ref, alice, reflectSub(
		sub(73, "always", nil, execMsg(ref2, reflectSub(
			sub(74, "never", nil, execMsg(q, obj{"enqueue": obj{"value": 6}}, nil)),
			sub(75, "never", nil, execMsg(hack, release, nil)),
		), nil)),
	))
	r.query("queue after nested calls", q, obj{"list": obj{}})

	// Other messages of the module, sent by a contract.
	wasmMsg := func(name string, body obj) obj { return obj{"wasm": obj{name: body}} }
	refInit := obj{"verifier": ref, "beneficiary": bob.String()}
	inst := obj{"code_id": hackatom, "msg": js(refInit), "funds": coins("12", "unibi"), "label": "child", "admin": ref}
	r.execute("contract instantiates", ref, alice, reflectSub(sub(80, "always", nil, wasmMsg("instantiate", inst))))
	inst["salt"] = []byte("salt")
	r.execute("contract instantiates by salt", ref, alice, reflectSub(sub(81, "always", nil, wasmMsg("instantiate2", inst))))
	r.execute("contract repeats the salt", ref, alice, reflectSub(sub(82, "always", nil, wasmMsg("instantiate2", inst))))
	r.query("result repeats the salt", ref, obj{"sub_msg_result": obj{"id": 82}})
	bad := obj{"code_id": hackatom, "msg": js(refInit), "funds": []obj{}, "label": ""}
	r.execute("contract gives no label", ref, alice, reflectSub(sub(83, "always", nil, wasmMsg("instantiate", bad))))
	r.query("result gives no label", ref, obj{"sub_msg_result": obj{"id": 83}})
	code := keeper.PredicableAddressGenerator(sdk.MustAccAddressFromBech32(ref), []byte("salt"), nil, false)
	hash := r.app.WasmKeeper.GetCodeInfo(r.ctx, hackatom).CodeHash
	child := code(r.ctx, hackatom, hash).String()
	r.execute("contract migrates its child", ref, alice, reflectMsg(wasmMsg("migrate", obj{"contract_addr": child, "new_code_id": burner, "msg": js(obj{"payout": carol.String()})})))
	r.execute("contract updates an admin", ref, alice, reflectMsg(wasmMsg("update_admin", obj{"contract_addr": child, "admin": bob.String()})))
	r.execute("contract lost the admin role", ref, alice, reflectMsg(wasmMsg("clear_admin", obj{"contract_addr": child})))

	// Coins and messages to other modules.
	send := func(n, denom string) obj {
		return obj{"bank": obj{"send": obj{"to_address": carol.String(), "amount": coins(n, denom)}}}
	}
	r.execute("contract sends to a new account", ref, alice, reflectSub(sub(90, "always", nil, send("25", "unibi"))))
	r.query("result of a send", ref, obj{"sub_msg_result": obj{"id": 90}})
	r.execute("contract sends too much", ref, alice, reflectSub(sub(91, "always", nil, send("999999999", "unibi"))))
	r.query("result sends too much", ref, obj{"sub_msg_result": obj{"id": 91}})
	r.execute("contract sends zero", ref, alice, reflectSub(sub(92, "always", nil, send("0", "unibi"))))
	r.query("result sends zero", ref, obj{"sub_msg_result": obj{"id": 92}})
	r.execute("contract sends a bad denom", ref, alice, reflectSub(sub(93, "always", nil, send("1", "!"))))
	r.query("result sends a bad denom", ref, obj{"sub_msg_result": obj{"id": 93}})
	r.execute("contract burns", ref, alice, reflectMsg(obj{"bank": obj{"burn": obj{"amount": coins("40", "uusd")}}}))
	bankSend := func(from, to string) obj {
		bz, err := (&bank.MsgSend{FromAddress: from, ToAddress: to, Amount: sdk.NewCoins(unibi(3))}).Marshal()
		check(err)
		return obj{"stargate": obj{"type_url": "/cosmos.bank.v1beta1.MsgSend", "value": bz}}
	}
	r.execute("stargate send", ref, alice, reflectMsg(bankSend(ref, bob.String())))
	r.execute("stargate send for another account", ref, alice, reflectMsg(bankSend(alice.String(), bob.String())))
	r.execute("stargate send from a bad address", ref, alice, reflectMsg(bankSend("nibi1bad", bob.String())))
	r.execute("stargate send to a bad address", ref, alice, reflectMsg(bankSend(ref, "cosmos1bad")))
	r.execute("stargate unknown type", ref, alice, reflectMsg(obj{"stargate": obj{"type_url": "/nope.Msg", "value": ""}}))
	r.execute("custom message", ref, alice, reflectMsg(obj{"custom": obj{"debug": "x"}}))

	// Protobuf that Go's generated code reads and stricter readers refuse.
	overlong := func(n byte) string { // a tenth byte with bits above 64
		return string([]byte{0x80 | n, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02})
	}
	stargate := func(name, value string) obj {
		return obj{"stargate": obj{"type_url": "/cosmwasm.wasm.v1." + name, "value": []byte(value)}}
	}
	init := string(js(obj{"verifier": ref, "beneficiary": bob.String()}))
	r.execute("number over 64 bits", ref, alice, reflectMsg(stargate("MsgInstantiateContract",
		field(1, ref)+"\x18"+overlong(byte(hackatom))+field(4, "label")+field(5, init))))
	r.execute("denom that is not UTF-8", ref, alice, reflectMsg(stargate("MsgExecuteContract",
		field(1, ref)+field(2, hack)+field(3, "{}")+field(5, field(1, "\xff")+field(2, "1")))))
	r.execute("label that is not UTF-8", ref, alice, reflectMsg(stargate("MsgInstantiateContract",
		field(1, ref)+"\x18"+string(rune(hackatom))+field(4, "\xff")+field(5, init))))
	r.execute("contract that is not UTF-8", ref, alice, reflectMsg(stargate("MsgExecuteContract",
		field(1, ref)+field(2, "\xff")+field(3, "{}"))))
	r.execute("permission that is not UTF-8", ref, alice, reflectMsg(stargate("MsgUpdateInstantiateConfig",
		field(1, ref)+"\x10"+string(rune(hackatom))+field(3, "\x08\x04"+field(3, "\xff")))))
	r.execute("upload address that is not UTF-8", ref, alice, reflectMsg(stargate("MsgAddCodeUploadParamsAddresses",
		field(1, ref)+field(2, "\xff"))))
	r.query("number over 64 bits in a gRPC query", ref, chainQuery(obj{"stargate": obj{
		"path": "/cosmos.bank.v1beta1.Query/AllBalances",
		"data": []byte(field(1, alice.String()) + field(2, "\x18"+overlong(5))),
	}}))

	// JSON of a contract that Go refuses, or accepts because it has no such field.
	echo := r.instantiate("echo", r.store("node/crates/wasm-host/testdata/echo.wasm", alice, nil), alice, obj{})
	if echo == "" {
		panic("no echo contract")
	}
	hexed := func(text string) string { return hex.EncodeToString([]byte(text)) }
	message := func(msg string) string { return `{"ok":{"messages":[{"id":1,"reply_on":"never","msg":` + msg + `}]}}` }
	clearAdmin := fmt.Sprintf(`{"wasm":{"clear_admin":{"contract_addr":%q,"admin":5}}}`, hack)
	instantiate := func(kind string) string {
		return fmt.Sprintf(`{"wasm":{%q:{"code_id":%d,"msg":"e30=","label":"x","salt":{}}}}`, kind, hackatom)
	}
	for _, c := range []struct{ name, answer string }{
		{"unused admin of another type", message(clearAdmin)},
		{"unused salt of another type", message(instantiate("instantiate"))},
		{"salt of another type", message(instantiate("instantiate2"))},
		{"IBC message of another type", message(`{"ibc":{"transfer":{"timeout":{"block":[]}}}}`)},
		{"IBC timestamp in a string", message(`{"ibc":{"transfer":{"timeout":{"timestamp":"7","block":5}}}}`)},
		{"IBC timestamp as a number", message(`{"ibc":{"transfer":{"timeout":{"timestamp":7,"block":5}}}}`)},
		{"IBC timestamp with a zero in front", message(`{"ibc":{"transfer":{"timeout":{"timestamp":"07","block":5}}}}`)},
		{"IBC timestamp null in a string", message(`{"ibc":{"transfer":{"timeout":{"timestamp":"null","block":5}}}}`)},
		{"IBC timestamp with a sign", message(`{"ibc":{"transfer":{"timeout":{"timestamp":"+7","block":5}}}}`)},
		{"nothing", ``},
		{"cut", `{"ok":{"data":`},
		{"more after the end", `{"ok":{}} x`},
		{"wrong quotes", `{'ok':{}}`},
		{"comma at the end", `{"ok":{},}`},
		{"no object", `[]`},
		{"undelegate of another type", message(`{"staking":{"undelegate":5}}`)},
		{"coins of another type", message(`{"bank":{"send":{"amount":[{"denom":[]}]}}}`)},
		{"coins that are no list", message(`{"bank":{"send":{"amount":{}}}}`)},
		{"two wrong types", `{"ok":{"data":true,"attributes":5}}`},
		{"vote without a name", message(`{"gov":{"vote":{"vote":null}}}`)},
		{"bytes out of range", `{"ok":{"data":[1,256]}}`},
		{"short base64", `{"ok":{"data":"AAAAA"}}`},
		{"base64 after the end", `{"ok":{"data":"AA==A"}}`},
		{"base64 with half its padding", `{"ok":{"data":"AA=\n"}}`},
	} {
		r.execute("answer: "+c.name, echo, alice, hexed(c.answer))
	}
	// The sum of the coins does not fit in 256 bits, so Go stops the transaction.
	most := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))
	tooMuch := message(fmt.Sprintf(`{"bank":{"send":{"to_address":%q,"amount":[{"denom":"unibi","amount":"%s"},{"denom":"unibi","amount":"1"}]}}}`, bob.String(), most))
	call := base64.StdEncoding.EncodeToString([]byte(strconv.Quote(hexed(tooMuch))))
	for _, c := range []struct{ name, limit string }{{"", "null"}, {" under a gas limit", "5000000"}} {
		r.execute("coins that are too large"+c.name, echo, alice, hexed(fmt.Sprintf(
			`{"ok":{"messages":[{"id":1,"reply_on":"never","gas_limit":%s,"msg":{"wasm":{"execute":{"contract_addr":%q,"msg":%q,"funds":[]}}}}]}}`, c.limit, echo, call)))
	}
	for _, c := range []struct{ name, request string }{
		{"cut", `{"bank":`},
		{"no object", `5`},
		{"bank", `{"bank":[]}`},
		{"supply", `{"bank":{"supply":"x"}}`},
		{"denom metadata", `{"bank":{"denom_metadata":"x"}}`},
		{"page", `{"bank":{"all_denom_metadata":{"pagination":{"limit":-1,"reverse":0}}}}`},
		{"IBC", `{"ibc":{"channel":{"port_id":1}}}`},
		{"validators", `{"staking":{"all_validators":true}}`},
		{"bonded denom", `{"staking":{"bonded_denom":true}}`},
		{"rewards", `{"distribution":{"delegation_total_rewards":[]}}`},
		{"smart", `{"wasm":{"smart":{"contract_addr":"x","msg":"*"}}}`},
		{"code", `{"wasm":{"code_info":{"code_id":1.5}}}`},
	} {
		r.sudo("query of another type: "+c.name, echo, hexed(c.request))
	}

	// Queries through the chain.
	wasmQuery := func(name string, body obj) obj { return chainQuery(obj{"wasm": obj{name: body}}) }
	r.query("chain smart", ref, wasmQuery("smart", obj{"contract_addr": hack, "msg": js(obj{"verifier": obj{}})}))
	r.query("chain smart fails", ref, wasmQuery("smart", obj{"contract_addr": hack, "msg": js(obj{"nope": obj{}})}))
	r.query("chain smart, no contract", ref, wasmQuery("smart", obj{"contract_addr": carol.String(), "msg": js(obj{})}))
	r.query("chain smart, bad address", ref, wasmQuery("smart", obj{"contract_addr": "nope", "msg": js(obj{})}))
	r.query("chain raw", ref, wasmQuery("raw", obj{"contract_addr": hack, "key": []byte("config")}))
	r.query("chain raw missing", ref, wasmQuery("raw", obj{"contract_addr": hack, "key": []byte("nope")}))
	r.query("chain contract info", ref, wasmQuery("contract_info", obj{"contract_addr": hack}))
	r.query("chain contract info missing", ref, wasmQuery("contract_info", obj{"contract_addr": carol.String()}))
	r.query("chain balance", ref, chainQuery(obj{"bank": obj{"balance": obj{"address": alice.String(), "denom": "unibi"}}}))
	r.query("chain all balances", ref, chainQuery(obj{"bank": obj{"all_balances": obj{"address": alice.String()}}}))
	r.query("chain stargate not allowed", ref, chainQuery(obj{"stargate": obj{"path": "/nope", "data": ""}}))

	// Direct reads of module records.
	raw := r.instantiate("module reader", extRaw, bob, obj{})
	r.query("module balances", raw, obj{"balances": obj{"addresses": []string{alice.String(), bob.String()}, "denom": "unibi"}})
	r.query("module balance missing", raw, obj{"balances": obj{"addresses": []string{hack}, "denom": "nope"}})

	// Pinning, migration and administration.
	gov := authority.String()
	r.msg("pin", &wasm.MsgPinCodes{Authority: gov, CodeIDs: []uint64{hackatom, queue}}, nil)
	r.msg("pin without authority", &wasm.MsgPinCodes{Authority: bob.String(), CodeIDs: []uint64{hackatom}}, nil)
	r.execute("pinned execute", hack, alice, release)
	r.query("chain pinned contract info", ref, wasmQuery("contract_info", obj{"contract_addr": hack}))
	r.msg("unpin", &wasm.MsgUnpinCodes{Authority: gov, CodeIDs: []uint64{hackatom}}, nil)
	migrate := func(name, sender string, code uint64, msg any) {
		r.msg(name, &wasm.MsgMigrateContract{Sender: sender, Contract: hack, CodeID: code, Msg: js(msg)}, nil)
	}
	payout := obj{"payout": carol.String()}
	migrate("migrate, wrong sender", bob.String(), burner, payout)
	migrate("migrate to private code of another", bob.String(), private, payout)
	migrate("migrate to unknown code", alice.String(), 99, payout)
	migrate("migrate, contract refuses", alice.String(), burner, obj{"nope": obj{}})
	migrate("migrate", alice.String(), burner, payout)
	migrate("migrate again, by governance", gov, private, obj{"verifier": bob.String()})
	r.msg("sudo message", &wasm.MsgSudoContract{Authority: gov, Contract: hack, Msg: js(obj{"steal_funds": obj{"recipient": carol.String(), "amount": coins("0", "unibi")}})}, nil)
	r.msg("update admin, wrong sender", &wasm.MsgUpdateAdmin{Sender: bob.String(), NewAdmin: carol.String(), Contract: hack}, nil)
	r.msg("update admin", &wasm.MsgUpdateAdmin{Sender: alice.String(), NewAdmin: bob.String(), Contract: hack}, nil)
	r.msg("clear admin", &wasm.MsgClearAdmin{Sender: bob.String(), Contract: hack}, nil)
	r.msg("update label", &wasm.MsgUpdateContractLabel{Sender: alice.String(), NewLabel: "läbel é\u0301", Contract: ref}, nil)
	r.msg("update label, unprintable", &wasm.MsgUpdateContractLabel{Sender: alice.String(), NewLabel: "a\u200bb", Contract: ref}, nil)
	only := wasm.AccessConfig{Permission: wasm.AccessTypeAnyOfAddresses, Addresses: []string{bob.String(), alice.String()}}
	r.msg("restrict code", &wasm.MsgUpdateInstantiateConfig{Sender: alice.String(), CodeID: hackatom, NewInstantiatePermission: &only}, nil)
	r.msg("restrict code, wrong sender", &wasm.MsgUpdateInstantiateConfig{Sender: bob.String(), CodeID: hackatom, NewInstantiatePermission: &only}, nil)
	r.msg("restrict uploads", &wasm.MsgUpdateParams{Authority: gov, Params: wasm.Params{CodeUploadAccess: only, InstantiateDefaultPermission: wasm.AccessTypeNobody}}, nil)
	r.msg("allow another uploader", &wasm.MsgAddCodeUploadParamsAddresses{Authority: gov, Addresses: []string{carol.String(), bob.String()}}, nil)
	r.msg("remove an uploader", &wasm.MsgRemoveCodeUploadParamsAddresses{Authority: gov, Addresses: []string{bob.String()}}, nil)
	r.msg("upload no longer allowed", &wasm.MsgStoreCode{Sender: bob.String(), WASMByteCode: []byte("x")}, nil)
	r.msg("upload with too much access", &wasm.MsgStoreCode{Sender: alice.String(), WASMByteCode: []byte("x"), InstantiatePermission: &wasm.AllowEverybody}, nil)

	// A contract with secondary indexes and snapshots.
	members := []obj{{"addr": alice.String(), "weight": 3}, {"addr": bob.String(), "weight": 5}}
	r.instantiate("group", group, authority, obj{"admin": bob.String(), "members": members})
	g := keeper.BuildContractAddressClassic(group, r.lastInstance()).String()
	r.execute("group update", g, bob, obj{"update_members": obj{"remove": []string{alice.String()}, "add": []obj{{"addr": carol.String(), "weight": 9}}}})
	r.query("group members", g, obj{"list_members": obj{}})

	// A multisig over that group: queries inside execute, and stored messages.
	cw3 := keeper.BuildContractAddressClassic(multisig, r.lastInstance()+1).String()
	r.msg("multisig", &wasm.MsgInstantiateContract{
		Sender: gov, CodeID: multisig, Label: "multisig", Msg: js(obj{
			"group_addr": g, "threshold": obj{"absolute_count": obj{"weight": 10}},
			"max_voting_period": obj{"height": 1000}, "executor": nil, "proposal_deposit": nil,
		}),
	}, nil)
	r.msg("fund the multisig", &bank.MsgSend{FromAddress: alice.String(), ToAddress: cw3, Amount: sdk.NewCoins(unibi(500))}, nil)
	r.execute("propose", cw3, bob, obj{"propose": obj{"title": "t", "description": "a < b & c > d", "latest": nil, "msgs": []obj{
		send("123", "unibi"), execMsg(q, obj{"enqueue": obj{"value": 42}}, nil),
	}}})
	r.execute("execute before it passes", cw3, bob, obj{"execute": obj{"proposal_id": 1}})
	r.execute("vote by a stranger", cw3, alice, obj{"vote": obj{"proposal_id": 1, "vote": "yes"}})
	r.execute("vote", cw3, carol, obj{"vote": obj{"proposal_id": 1, "vote": "yes"}})
	r.query("proposals", cw3, obj{"list_proposals": obj{}})
	r.execute("execute the proposal", cw3, bob, obj{"execute": obj{"proposal_id": 1}})
	r.query("votes", cw3, obj{"list_votes": obj{"proposal_id": 1}})

	r.query("group member at height", g, obj{"member": obj{"addr": alice.String(), "at_height": r.ctx.BlockHeight()}})
}

// lastInstance is the sequence number of the newest contract.
func (r *recorder) lastInstance() uint64 {
	return r.app.WasmKeeper.PeekAutoIncrementID(r.ctx, wasm.KeySequenceInstanceID) - 1
}
