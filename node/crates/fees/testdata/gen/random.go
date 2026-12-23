package main

import (
	"fmt"
	"math"
	"math/big"
	"math/rand"
	"os"
	"sort"
	"strings"

	"github.com/cosmos/gogoproto/proto"
	"github.com/holiman/uint256"
	"google.golang.org/protobuf/encoding/protowire"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	auth "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/node/crates/fees/testdata/badaddr"
)

var maxUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// randomModule runs n random messages and n random queries. Messages are built
// as bytes, because the Go types cannot hold most invalid ones.
type randomModule struct {
	*rand.Rand
	chain  *app.NibiruApp
	ctx    sdk.Context
	people []sdk.AccAddress // the first ones hold coins
	run    func(name string, limit uint64, value []byte, msg sdk.Msg, setup func(sdk.Context)) message
	ask    func(name, path string, data []byte)
}

func pick[T any](r *rand.Rand, options ...T) T { return options[r.Intn(len(options))] }

func (r randomModule) messages(n int, seed int64) (out []message) {
	undecoded := 0
	for i := 0; len(out) < n; i++ {
		name := fmt.Sprintf("seed %d message %d", seed, i)
		var msg sdk.Msg
		var value []byte
		if r.Intn(2) == 0 {
			msg, value = &bank.MsgSend{}, r.send()
		} else {
			msg, value = &bank.MsgMultiSend{}, r.multi()
		}
		if r.Intn(40) == 0 {
			value = r.damage(value)
		}
		// The transaction decoder refuses these before the bank sees them.
		if err := proto.Unmarshal(value, msg); err != nil {
			undecoded++
			continue
		}
		setup := r.setup()
		m := r.run(name, 0, value, msg, setup)
		if m.Gas > 0 && r.Intn(3) == 0 {
			m = r.run(name+", gas limit", 1+uint64(r.Int63n(int64(m.Gas)+1)), value, msg, setup)
		}
		out = append(out, m)
	}
	fmt.Fprintln(os.Stderr, "messages that Go cannot decode:", undecoded)
	return out
}

// setup changes the state that a message runs on.
func (r randomModule) setup() func(sdk.Context) {
	var steps []func(sdk.Context)
	for range r.Intn(3) {
		who, wei := pick(r.Rand, r.people...), uint256.NewInt(uint64(r.Int63n(pick(r.Rand, int64(3), 1e12, 5e13))))
		steps = append(steps, func(ctx sdk.Context) { r.chain.BankKeeper.AddWei(ctx, who, wei) })
	}
	if r.Intn(8) == 0 {
		steps = append(steps, func(ctx sdk.Context) {
			if err := r.chain.BankKeeper.SetParams(ctx, bank.Params{DefaultSendEnabled: false}); err != nil {
				panic(err)
			}
		})
	}
	if r.Intn(4) == 0 {
		denom, on := pick(r.Rand, "unibi", "uon", "uoff", "tf/coin0"), r.Intn(2) == 0
		steps = append(steps, func(ctx sdk.Context) { r.chain.BankKeeper.SetSendEnabled(ctx, denom, on) })
	}
	if r.Intn(6) == 0 {
		// Not reachable through supply. It tests the overflow of a balance.
		who, less := pick(r.Rand, r.people...), big.NewInt(r.Int63n(50))
		steps = append(steps, func(ctx sdk.Context) {
			store := ctx.KVStore(storeKey(r.chain, "bank"))
			amount := new(big.Int).Sub(maxUint256, less).String()
			store.Set(append(bank.CreateAccountBalancesPrefix(who), "uhuge"...), []byte(amount))
		})
	}
	return func(ctx sdk.Context) {
		for _, step := range steps {
			step(ctx)
		}
	}
}

func (r randomModule) address() string {
	a := pick(r.Rand, r.people...)
	if r.Intn(9) == 0 {
		names := []string{"nobody", "feeibc"}
		for name := range r.chain.AccountKeeper.GetModulePermissions() {
			names = append(names, name)
		}
		sort.Strings(names)
		a = auth.NewModuleAddress(pick(r.Rand, names...))
	}
	text := a.String()
	switch r.Intn(120) {
	case 0:
		return "x\xff"
	case 1, 2, 3, 4, 5, 6, 7:
		return badaddr.Random(r.Rand, a)
	}
	return text
}

func (r randomModule) denom() string {
	if r.Intn(40) == 0 {
		return pick(r.Rand, "", "x", "ab", "1abc", "uni\xff", "uni bi", "ünibi", strings.Repeat("d", 128), strings.Repeat("d", 129))
	}
	return pick(r.Rand, "unibi", "unibi", "unibi", "uon", "tf/coin0", "tf/coin1", "tf/coin2", "uhuge",
		pick(r.Rand, "uoff", "nothing", "many001", "many119"))
}

func (r randomModule) amount() string {
	if r.Intn(25) == 0 {
		return pick(r.Rand, "", "0", "-0", "-1", "+5", "007", "1_000", " 1", "1e3", "0x10", "\xff",
			maxUint256.String(), "-"+maxUint256.String(), new(big.Int).Add(maxUint256, big.NewInt(1)).String(),
			new(big.Int).Lsh(big.NewInt(1), 255).String())
	}
	if r.Intn(12) == 0 {
		// Around whole balances.
		return pick(r.Rand, "50", "51", "100", "101", "1000000", "1000001", "999999")
	}
	return fmt.Sprint(1 + r.Int63n(40))
}

// rawCoin is a coin as a message may write it.
type rawCoin struct{ denom, amount string }

func (r randomModule) coins() []rawCoin {
	byDenom := map[string]rawCoin{}
	for range pick(r.Rand, 1, 1, 1, 2, 3) {
		denom := r.denom()
		byDenom[denom] = rawCoin{denom, r.amount()}
	}
	return r.disorder(sorted(byDenom))
}

func sorted(coins map[string]rawCoin) (out []rawCoin) {
	for _, c := range coins {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].denom < out[j].denom })
	return out
}

func (r randomModule) disorder(coins []rawCoin) []rawCoin {
	if r.Intn(20) > 0 || len(coins) == 0 {
		return coins
	}
	switch r.Intn(4) {
	case 0:
		return append(coins, coins[0])
	case 1:
		return append(coins[:1:1], coins...)
	case 2:
		coins[0], coins[len(coins)-1] = coins[len(coins)-1], coins[0]
		return coins
	}
	return nil
}

func field(b []byte, n protowire.Number, value []byte) []byte {
	return protowire.AppendBytes(protowire.AppendTag(b, n, protowire.BytesType), value)
}

func putCoins(b []byte, n protowire.Number, coins []rawCoin) []byte {
	for _, c := range coins {
		coin := field(nil, 1, []byte(c.denom))
		if c.amount != "" {
			coin = field(coin, 2, []byte(c.amount))
		}
		b = field(b, n, coin)
	}
	return b
}

func (r randomModule) send() []byte {
	b := field(nil, 1, []byte(r.address()))
	return putCoins(field(b, 2, []byte(r.address())), 3, r.coins())
}

func (r randomModule) multi() []byte {
	var outputs []byte
	total := map[string]*big.Int{}
	// Some messages have large amounts next to outputs without coins.
	large := r.Intn(10) == 0
	for range pick(r.Rand, 0, 1, 1, 2, 2, 3, 4, 20) {
		coins := r.coins()
		if large && r.Intn(4) > 0 {
			coins = pick(r.Rand, []rawCoin{{"unibi", maxUint256.String()}}, []rawCoin{{"unibi", "1"}}, []rawCoin{})
		}
		outputs = field(outputs, 2, putCoins(field(nil, 1, []byte(r.address())), 2, coins))
		for _, c := range coins {
			n, ok := new(big.Int).SetString(c.amount, 10)
			if !ok {
				n = big.NewInt(1)
			}
			if total[c.denom] == nil {
				total[c.denom] = new(big.Int)
			}
			total[c.denom].Add(total[c.denom], n)
		}
	}
	input := map[string]rawCoin{}
	for denom, n := range total {
		if r.Intn(30) == 0 {
			n.Add(n, big.NewInt(1))
		}
		input[denom] = rawCoin{denom, n.String()}
	}
	coins := r.disorder(sorted(input))
	// Go cannot decode an input over 256 bits.
	if large || r.Intn(20) == 0 {
		coins = r.coins()
	}
	var b []byte
	for range pick(r.Rand, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 1, 0, 2) {
		b = field(b, 1, putCoins(field(nil, 1, []byte(r.address())), 2, coins))
	}
	return append(b, outputs...)
}

// damage changes, cuts or extends encoded bytes.
func (r randomModule) damage(b []byte) []byte {
	b = append([]byte{}, b...)
	switch {
	case len(b) == 0 || r.Intn(4) == 0:
		// Unknown fields, which the bank's own decoder skips.
		return pick(r.Rand, field(b, 15, []byte("more")), append(b, 0x78, 1), append(b, 0x7b, 0x7c), append(b, 0x7b), append(b, 0, 0),
			append(b, 0x7b, 0x84, 1), append(append(b, 0x78), 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x21))
	case r.Intn(3) == 0:
		return b[:r.Intn(len(b))]
	}
	b[r.Intn(len(b))] ^= byte(1 << r.Intn(8))
	return b
}

func (r randomModule) queries(n int, seed int64) {
	number := func() uint64 {
		return pick(r.Rand, 0, 1, 2, uint64(r.Intn(15)), uint64(r.Intn(130)), 100, math.MaxInt64, math.MaxUint64, math.MaxUint64-2)
	}
	page := func(b []byte, n protowire.Number) []byte {
		if r.Intn(8) == 0 {
			return b
		}
		var p []byte
		if r.Intn(3) == 0 {
			key := pick(r.Rand, "", "many", "many050", "many0500", "many119", "tf/coin3", "unibi", "uoff", "zzz", "\x00", "\xff", "\xff\xff")
			p = field(p, 1, []byte(key))
		}
		// Fields 2 to 5 are offset, limit, count_total and reverse.
		for i, v := range []uint64{number() * uint64(r.Intn(2)), number(), uint64(r.Intn(2)), uint64(r.Intn(2))} {
			if v > 0 && !(i == 0 && len(p) > 2 && r.Intn(5) > 0) {
				p = protowire.AppendVarint(protowire.AppendTag(p, protowire.Number(i+2), protowire.VarintType), v)
			}
		}
		return field(b, n, p)
	}
	for i := range n {
		var path string
		var data []byte
		switch r.Intn(10) {
		case 0:
			path, data = "bank.v1beta1.Query/Balance", field(field(nil, 1, []byte(r.address())), 2, []byte(r.denom()))
		case 1:
			path, data = "bank.v1beta1.Query/SupplyOf", field(nil, 1, []byte(r.denom()))
		case 2:
			path, data = "auth.v1beta1.Query/Account", field(nil, 1, []byte(r.address()))
		case 3, 4:
			path, data = "bank.v1beta1.Query/TotalSupply", page(nil, 1)
		case 5, 6:
			path, data = "bank.v1beta1.Query/SpendableBalances", page(field(nil, 1, []byte(r.address())), 2)
		default:
			path, data = "bank.v1beta1.Query/AllBalances", page(field(nil, 1, []byte(r.address())), 2)
		}
		if r.Intn(20) == 0 {
			data = r.damage(data)
		}
		r.ask(fmt.Sprintf("seed %d query %d %s", seed, i, path), "/cosmos."+path, data)
	}
}
