package main

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"math"
	"math/rand"
	"sort"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/cosmos/gogoproto/proto"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// message is one bank message, run on the module state. Its writes are dropped.
type message struct {
	Name    string `json:"name"`
	Sender  string `json:"sender"`
	TypeURL string `json:"type_url"`
	Value   string `json:"value"`
	// GasLimit is zero for no limit.
	GasLimit uint64 `json:"gas_limit,omitempty"`

	Setup     map[string]*string `json:"setup"`
	Codespace string             `json:"codespace"`
	Code      uint32             `json:"code"`
	Gas       uint64             `json:"gas"`
	Events    []event            `json:"events"`
	Changes   map[string]*string `json:"changes"`
}

type queryCase struct {
	Name     string `json:"name"`
	Path     string `json:"path"`
	Request  string `json:"request"`
	GrpcCode uint32 `json:"grpc_code"`
	Response string `json:"response"`
}

func unibiCoins(n int64) sdk.Coins { return sdk.NewCoins(sdk.NewInt64Coin("unibi", n)) }

// moduleVectors runs the fixed cases, or count random messages and as many
// queries when count is not zero.
func moduleVectors(chain *app.NibiruApp, ctx sdk.Context, count int, seed int64) map[string]any {
	person := func(b byte) sdk.AccAddress {
		out := make(sdk.AccAddress, 20)
		for i := range out {
			out[i] = b
		}
		return out
	}
	alice, bob, fresh := person(0x11), person(0x12), person(0x13)
	c := func(denom string, n int64) sdk.Coin { return sdk.Coin{Denom: denom, Amount: sdkmath.NewInt(n)} }

	held := sdk.NewCoins(c("unibi", 1_000_000), c("uoff", 50), c("uon", 50))
	for i := range 9 {
		held = held.Add(c(fmt.Sprintf("tf/coin%d", i), int64(100+i)))
	}
	// More denoms than the default page holds.
	many := sdk.NewCoins()
	for i := range 120 {
		many = many.Add(c(fmt.Sprintf("many%03d", i), int64(1+i)))
	}
	for addr, coins := range map[string]sdk.Coins{string(alice): held, string(bob): many} {
		if err := testapp.FundAccount(chain.BankKeeper, ctx, sdk.AccAddress(addr), coins); err != nil {
			panic(err)
		}
	}
	chain.BankKeeper.SetSendEnabled(ctx, "uoff", false)
	chain.BankKeeper.SetSendEnabled(ctx, "uon", true)
	initial := dump(chain, ctx)

	var messages []message
	exec := func(name string, limit uint64, value []byte, msg sdk.Msg, setup func(sdk.Context)) message {
		base, _ := ctx.CacheContext()
		setup(base)
		before := dump(chain, base)
		m := message{
			Name: name, Sender: alice.String(), TypeURL: sdk.MsgTypeURL(msg), Value: hex.EncodeToString(value),
			GasLimit: limit, Setup: diff(initial, before), Events: []event{},
		}
		meter := sdk.NewInfiniteGasMeter()
		if limit > 0 {
			meter = sdk.NewGasMeter(limit)
		}
		branch, _ := base.WithGasMeter(meter).CacheContext()
		result, err := func() (r *sdk.Result, err error) {
			defer func() {
				p := recover()
				if out, ok := p.(sdk.ErrorOutOfGas); ok {
					err = sdkioerrors.Wrap(sdkerrors.ErrOutOfGas, out.Descriptor)
				} else if p != nil {
					err = sdkioerrors.Wrap(sdkioerrors.ErrPanic, fmt.Sprint(p))
				}
			}()
			if err := msg.ValidateBasic(); err != nil {
				return nil, err
			}
			m.Sender = msg.GetSigners()[0].String()
			return chain.MsgServiceRouter().Handler(msg)(branch, msg)
		}()
		m.Codespace, m.Code, _ = sdkioerrors.ABCIInfo(err, false)
		m.Gas = meter.GasConsumed()
		if err == nil {
			for _, e := range result.GetEvents() {
				out := event{Kind: e.Type, Attributes: [][2]string{}}
				for _, a := range e.Attributes {
					out.Attributes = append(out.Attributes, [2]string{a.Key, a.Value})
				}
				m.Events = append(m.Events, out)
			}
			// Reading the result must not use the rest of the message's gas.
			m.Changes = diff(before, dump(chain, branch.WithGasMeter(sdk.NewInfiniteGasMeter())))
		}
		return m
	}
	run := func(name string, off bool, msg sdk.Msg) {
		value, err := proto.Marshal(msg)
		if err != nil {
			panic(err)
		}
		messages = append(messages, exec(name, 0, value, msg, func(ctx sdk.Context) {
			if off {
				if err := chain.BankKeeper.SetParams(ctx, bank.Params{DefaultSendEnabled: false}); err != nil {
					panic(err)
				}
			}
		}))
	}
	send := func(to string, coins ...sdk.Coin) *bank.MsgSend {
		return &bank.MsgSend{FromAddress: alice.String(), ToAddress: to, Amount: coins}
	}
	in := func(coins ...sdk.Coin) bank.Input { return bank.NewInput(alice, coins) }
	out := func(to sdk.AccAddress, coins ...sdk.Coin) bank.Output { return bank.NewOutput(to, coins) }
	multi := func(input bank.Input, outputs ...bank.Output) *bank.MsgMultiSend {
		return bank.NewMsgMultiSend([]bank.Input{input}, outputs)
	}

	var queries []queryCase
	askRaw := func(name, path string, data []byte) *abci.ResponseQuery {
		defer func() {
			// The gRPC server answers a panic with this code.
			if p := recover(); p != nil {
				queries = append(queries, queryCase{Name: name, Path: path, Request: hex.EncodeToString(data), GrpcCode: uint32(codes.Internal)})
			}
		}()
		res, err := chain.GRPCQueryRouter().Route(path)(ctx, abci.RequestQuery{Path: path, Data: data})
		q := queryCase{Name: name, Path: path, Request: hex.EncodeToString(data)}
		if err != nil {
			q.GrpcCode = uint32(status.Code(err))
		} else {
			q.Response = hex.EncodeToString(res.Value)
		}
		queries = append(queries, q)
		return &res
	}
	if count > 0 {
		r := randomModule{
			Rand: rand.New(rand.NewSource(seed)), chain: chain, ctx: ctx,
			people: []sdk.AccAddress{alice, alice, alice, bob, fresh, make(sdk.AccAddress, 32)},
			run:    exec, ask: func(name, path string, data []byte) { askRaw(name, path, data) },
		}
		messages = r.messages(count, seed)
		r.queries(count, seed)
		return map[string]any{"initial": initial, "messages": messages, "queries": queries}
	}

	run("send", false, send(bob.String(), c("unibi", 5)))
	run("send all to a new account", false, send(fresh.String(), c("unibi", 1_000_000)))
	run("send to self", false, send(alice.String(), c("unibi", 5)))
	run("send two denoms", false, send(bob.String(), c("tf/coin0", 100), c("uon", 1)))
	run("send too much", false, send(bob.String(), c("unibi", 1_000_001)))
	run("send unheld denom", false, send(bob.String(), c("nothing", 1)))
	run("send disabled denom", false, send(bob.String(), c("uoff", 1)))
	run("send disabled second denom", false, send(bob.String(), c("unibi", 1), c("uoff", 1)))
	run("send nothing", false, send(bob.String()))
	run("send zero", false, send(bob.String(), c("unibi", 0)))
	run("send negative", false, send(bob.String(), c("unibi", -1)))
	run("send unsorted", false, send(bob.String(), c("uon", 1), c("unibi", 1)))
	run("send duplicate", false, send(bob.String(), c("unibi", 1), c("unibi", 1)))
	run("send bad denom", false, send(bob.String(), c("x", 1)))
	run("send to bad address", false, send("nibi1qqqq", c("unibi", 1)))
	run("send to other prefix", false, send(sdk.MustBech32ifyAddressBytes("cosmos", bob), c("unibi", 1)))
	run("send to empty address", false, send("", c("unibi", 1)))
	// Go decodes text that is not UTF-8 and checks it afterwards.
	const notUTF8 = "nibi1\xff\xfe"
	badCoin := c("uni\xff", 1)
	run("send from invalid UTF-8", false, &bank.MsgSend{FromAddress: notUTF8, ToAddress: bob.String(), Amount: unibiCoins(1)})
	run("send to invalid UTF-8", false, send(notUTF8, c("unibi", 1)))
	run("send denom invalid UTF-8", false, send(bob.String(), badCoin))
	run("multi input invalid UTF-8", false, multi(bank.Input{Address: notUTF8, Coins: unibiCoins(1)}, out(bob, c("unibi", 1))))
	run("multi output invalid UTF-8", false, multi(in(c("unibi", 1)), bank.Output{Address: notUTF8, Coins: unibiCoins(1)}))
	run("multi denom invalid UTF-8", false, multi(in(badCoin), out(bob, badCoin)))
	run("send, default off", true, send(bob.String(), c("unibi", 1)))
	run("send enabled denom, default off", true, send(bob.String(), c("uon", 1)))
	names := []string{"feeibc", "nobody"}
	for name := range chain.AccountKeeper.GetModulePermissions() {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		run("send to module "+name, false, send(auth.NewModuleAddress(name).String(), c("unibi", 1)))
	}

	run("multi", false, multi(in(c("unibi", 10)), out(bob, c("unibi", 4)), out(fresh, c("unibi", 6))))
	run("multi without nibi", false, multi(in(c("uon", 10)), out(bob, c("uon", 10))))
	run("multi, some with nibi", false, multi(in(c("unibi", 1), c("uon", 10)), out(bob, c("uon", 10)), out(fresh, c("unibi", 1))))
	run("multi same recipient twice", false, multi(in(c("unibi", 3)), out(fresh, c("unibi", 1)), out(fresh, c("unibi", 2))))
	run("multi sums differ", false, multi(in(c("unibi", 10)), out(bob, c("unibi", 9))))
	run("multi denoms differ", false, multi(in(c("unibi", 10)), out(bob, c("uon", 10))))
	run("multi extra output denom", false, multi(in(c("unibi", 10)), out(bob, c("unibi", 10), c("uon", 10))))
	run("multi no inputs", false, bank.NewMsgMultiSend(nil, []bank.Output{out(bob, c("unibi", 1))}))
	run("multi two inputs", false, bank.NewMsgMultiSend([]bank.Input{in(c("unibi", 1)), in(c("unibi", 1))}, []bank.Output{out(bob, c("unibi", 2))}))
	run("multi no outputs", false, multi(in(c("unibi", 1))))
	run("multi empty output", false, multi(in(c("unibi", 1)), out(bob, c("unibi", 1)), out(fresh)))
	// The first problem decides the error: a sum over 256 bits, or an output without coins.
	most := sdk.Coin{Denom: "unibi", Amount: sdkmath.NewIntFromBigInt(maxUint256)}
	run("multi sum over 256 bits, then an empty output", false, multi(in(c("unibi", 1)), out(bob, most), out(bob, c("unibi", 1)), out(fresh)))
	run("multi empty output, then a sum over 256 bits", false, multi(in(c("unibi", 1)), out(bob, most), out(fresh), out(bob, c("unibi", 1))))
	run("multi disabled denom", false, multi(in(c("uoff", 1)), out(bob, c("uoff", 1))))
	run("multi to blocked module", false, multi(in(c("unibi", 2)), out(bob, c("unibi", 1)), out(auth.NewModuleAddress("evm"), c("unibi", 1))))
	run("multi too much", false, multi(in(c("unibi", 2_000_000)), out(bob, c("unibi", 2_000_000))))

	ask := func(name, path string, req proto.Message) *abci.ResponseQuery {
		data, err := proto.Marshal(req)
		if err != nil {
			panic(err)
		}
		return askRaw(name, path, data)
	}
	// Found by random cases. Go reads amounts in any base, and a coin may lack one.
	for _, amount := range []string{"", "0x10", "010", "1_000", "+5", "-0", "0b11", "08", "1__0", "1_"} {
		coins := []rawCoin{{"unibi", amount}}
		party := func(n protowire.Number, a sdk.AccAddress) []byte {
			return field(nil, n, putCoins(field(nil, 1, []byte(a.String())), 2, coins))
		}
		for _, raw := range [][]byte{
			putCoins(field(field(nil, 1, []byte(alice.String())), 2, []byte(bob.String())), 3, coins),
			append(party(1, alice), party(2, bob)...),
		} {
			var msg sdk.Msg = &bank.MsgSend{}
			if raw[1] != 43 { // An address alone is 43 bytes long.
				msg = &bank.MsgMultiSend{}
			}
			if err := proto.Unmarshal(raw, msg); err != nil {
				continue // The transaction decoder refuses it.
			}
			messages = append(messages, exec(fmt.Sprintf("%T with amount %q", msg, amount), 0, raw, msg, func(sdk.Context) {}))
		}
	}
	// A contract's messages do not pass the strict checks of a transaction, so
	// numbers may be longer than 64 bits. Here a coin's length and first tag are.
	long := func(n int) []byte {
		return []byte{byte(n) | 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02}
	}
	coin := append(append(long(0x0a), "\x05unibi"...), "\x12\x015"...)
	longCoin := func(b []byte, tag byte) []byte {
		return append(append(append(b, tag), long(len(coin))...), coin...)
	}
	longParty := func(n protowire.Number, a sdk.AccAddress) []byte {
		return field(nil, n, longCoin(field(nil, 1, []byte(a.String())), 0x12))
	}
	for _, m := range []struct {
		msg sdk.Msg
		raw []byte
	}{
		{&bank.MsgSend{}, longCoin(field(field(nil, 1, []byte(alice.String())), 2, []byte(bob.String())), 0x1a)},
		{&bank.MsgMultiSend{}, append(longParty(1, alice), longParty(2, bob)...)},
	} {
		if err := proto.Unmarshal(m.raw, m.msg); err != nil {
			panic(err)
		}
		messages = append(messages, exec(fmt.Sprintf("%T with numbers over 64 bits", m.msg), 0, m.raw, m.msg, func(sdk.Context) {}))
	}
	for _, limit := range []uint64{500, 2500, 6000, 12000} {
		msg := send(fresh.String(), c("unibi", 5))
		raw, err := proto.Marshal(msg)
		if err != nil {
			panic(err)
		}
		messages = append(messages, exec(fmt.Sprintf("send with gas limit %d", limit), limit, raw, msg, func(sdk.Context) {}))
	}

	const bankQuery, authQuery = "/cosmos.bank.v1beta1.Query/", "/cosmos.auth.v1beta1.Query/"
	ask("balance", bankQuery+"Balance", &bank.QueryBalanceRequest{Address: alice.String(), Denom: "unibi"})
	ask("no balance", bankQuery+"Balance", &bank.QueryBalanceRequest{Address: fresh.String(), Denom: "unibi"})
	ask("balance bad denom", bankQuery+"Balance", &bank.QueryBalanceRequest{Address: alice.String(), Denom: "x"})
	ask("balance bad address", bankQuery+"Balance", &bank.QueryBalanceRequest{Address: "nibi1q", Denom: "unibi"})
	ask("supply of", bankQuery+"SupplyOf", &bank.QuerySupplyOfRequest{Denom: "uon"})
	ask("supply of unknown", bankQuery+"SupplyOf", &bank.QuerySupplyOfRequest{Denom: "nothing"})
	ask("supply of bad denom", bankQuery+"SupplyOf", &bank.QuerySupplyOfRequest{Denom: ""})
	ask("account", authQuery+"Account", &auth.QueryAccountRequest{Address: alice.String()})
	ask("module account", authQuery+"Account", &auth.QueryAccountRequest{Address: auth.NewModuleAddress("evm").String()})
	ask("no account", authQuery+"Account", &auth.QueryAccountRequest{Address: fresh.String()})
	ask("account empty address", authQuery+"Account", &auth.QueryAccountRequest{})
	ask("account bad address", authQuery+"Account", &auth.QueryAccountRequest{Address: "nibi1q"})

	pages := []*query.PageRequest{nil, {}, {Limit: 4}, {Limit: 4, CountTotal: true}, {Limit: 4, Reverse: true}, {Offset: 3, Limit: 4},
		{Offset: 3, Limit: 4, CountTotal: true, Reverse: true}, {Offset: 118, Limit: 4}, {Offset: 500, Limit: 4, CountTotal: true},
		{Limit: math.MaxUint64}, {Offset: 1, Key: []byte("many"), Limit: 4}, {Key: []byte("many050"), CountTotal: true}, {Limit: 120}, {Limit: 119}}
	for i, page := range pages {
		for _, who := range []sdk.AccAddress{alice, bob, fresh} {
			ask(fmt.Sprintf("all balances of %x page %d", who[0], i), bankQuery+"AllBalances", &bank.QueryAllBalancesRequest{Address: who.String(), Pagination: page})
		}
		ask(fmt.Sprintf("spendable page %d", i), bankQuery+"SpendableBalances", &bank.QuerySpendableBalancesRequest{Address: alice.String(), Pagination: page})
		ask(fmt.Sprintf("total supply page %d", i), bankQuery+"TotalSupply", &bank.QueryTotalSupplyRequest{Pagination: page})
	}
	// Found by random cases.
	for i, page := range []*query.PageRequest{
		{Key: []byte("many0500"), Limit: 2, Reverse: true}, {Key: []byte("many050"), Limit: 2, Reverse: true}, {Key: []byte("zzz"), Limit: 2, Reverse: true},
		{Key: []byte("many119"), Limit: 2, Reverse: true},
		{Offset: 5, Limit: math.MaxUint64}, {Offset: 5, Limit: math.MaxUint64 - 5}, {Offset: 5, Limit: math.MaxUint64 - 2, CountTotal: true},
	} {
		ask(fmt.Sprintf("odd page %d", i), bankQuery+"AllBalances", &bank.QueryAllBalancesRequest{Address: bob.String(), Pagination: page})
		ask(fmt.Sprintf("odd supply page %d", i), bankQuery+"TotalSupply", &bank.QueryTotalSupplyRequest{Pagination: page})
	}
	// An empty key counts as a key. The Go types cannot write one.
	limit := field(nil, 1, nil)
	limit = protowire.AppendVarint(protowire.AppendTag(limit, 3, protowire.VarintType), 2)
	offset := protowire.AppendVarint(protowire.AppendTag(limit, 2, protowire.VarintType), 5)
	askRaw("empty key", bankQuery+"TotalSupply", field(nil, 1, limit))
	askRaw("empty key and offset", bankQuery+"TotalSupply", field(nil, 1, offset))
	// Go drops the bits of a number over 64 bits, and does not compare the
	// numbers at both ends of an unknown group.
	tooLong := append(bytes.Repeat([]byte{0xff}, 9), 0x21)
	askRaw("limit over 64 bits", bankQuery+"AllBalances", field(field(nil, 1, []byte(bob.String())), 2, append([]byte{0x18}, tooLong...)))
	uon := field(nil, 1, []byte("uon"))
	askRaw("tag over 64 bits", bankQuery+"SupplyOf", append([]byte{0x8a, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x80, 0x02}, uon[1:]...))
	askRaw("unknown group", bankQuery+"SupplyOf", append(uon[:len(uon):len(uon)], 0x1b, 0x08, 0x01, 0x24))
	askRaw("end of no group", bankQuery+"SupplyOf", append(uon[:len(uon):len(uon)], 0x24))
	ask("all balances bad address", bankQuery+"AllBalances", &bank.QueryAllBalancesRequest{Address: "x"})
	// Follow next_key to the end, in both directions.
	for _, reverse := range []bool{false, true} {
		var next []byte
		for i := 0; i == 0 || next != nil; i++ {
			req := &bank.QueryAllBalancesRequest{Address: bob.String(), Pagination: &query.PageRequest{Key: next, Limit: 50, Reverse: reverse}}
			res := ask(fmt.Sprintf("follow keys, reverse %t, page %d", reverse, i), bankQuery+"AllBalances", req)
			var page bank.QueryAllBalancesResponse
			if err := proto.Unmarshal(res.Value, &page); err != nil {
				panic(err)
			}
			next = page.Pagination.NextKey
		}
	}
	return map[string]any{"initial": initial, "messages": messages, "queries": queries}
}
