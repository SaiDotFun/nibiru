// Command gen writes bank.json: operations applied to the Go bank keeper, with
// the events, error and store changes of each one, then bank messages and
// queries through the Go routers. Run from the repo root:
//
//	go run ./node/crates/fees/testdata/gen > node/crates/fees/testdata/bank.json
//
// With -random 3000 -seed 7 it writes random messages and queries instead.
// Replay those by setting BANK_VECTORS to the file. When one differs, add it
// to moduleVectors as a named case.
package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"math/big"
	"math/rand"
	"os"

	sdkioerrors "cosmossdk.io/errors"
	sdkmath "cosmossdk.io/math"
	"github.com/holiman/uint256"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

type coin struct {
	Denom  string `json:"denom"`
	Amount string `json:"amount"`
}

type op struct {
	Op    string `json:"op"`
	From  string `json:"from,omitempty"`
	To    string `json:"to,omitempty"`
	Wei   string `json:"wei,omitempty"`
	Coins []coin `json:"coins,omitempty"`
}

type event struct {
	Kind       string      `json:"kind"`
	Attributes [][2]string `json:"attributes"`
}

type step struct {
	op
	Codespace string             `json:"codespace,omitempty"`
	Code      uint32             `json:"code,omitempty"`
	Log       string             `json:"log,omitempty"`
	Events    []event            `json:"events,omitempty"`
	Changes   map[string]*string `json:"changes,omitempty"`
	// Delta is the wei block delta after the step.
	Delta string `json:"delta"`
}

var stores = []string{"acc", "bank"}

// storeKey finds a store by name, whichever way the app wired it.
func storeKey(chain *app.NibiruApp, name string) storetypes.StoreKey {
	for _, key := range chain.GetStoreKeys() {
		if key.Name() == name {
			return key
		}
	}
	panic("no store " + name)
}

// dump returns every record as "store/hex key" to hex value.
func dump(chain *app.NibiruApp, ctx sdk.Context) map[string]string {
	out := map[string]string{}
	for _, name := range stores {
		it := ctx.KVStore(storeKey(chain, name)).Iterator(nil, nil)
		for ; it.Valid(); it.Next() {
			out[name+"/"+hex.EncodeToString(it.Key())] = hex.EncodeToString(it.Value())
		}
		_ = it.Close()
	}
	return out
}

func diff(before, after map[string]string) map[string]*string {
	out := map[string]*string{}
	for k := range before {
		if _, ok := after[k]; !ok {
			out[k] = nil
		}
	}
	for k, v := range after {
		if old, ok := before[k]; !ok || old != v {
			out[k] = &v
		}
	}
	return out
}

func (o op) apply(chain *app.NibiruApp, ctx sdk.Context) (err error) {
	defer func() {
		if r := recover(); r != nil {
			err = sdkioerrors.Wrap(sdkioerrors.ErrPanic, fmt.Sprint(r))
		}
	}()
	from, to := sdk.AccAddress(unhex(o.From)), sdk.AccAddress(unhex(o.To))
	coins := sdk.Coins{}
	for _, c := range o.Coins {
		amount, ok := sdkmath.NewIntFromString(c.Amount)
		if !ok {
			return errors.New("bad amount")
		}
		coins = append(coins, sdk.Coin{Denom: c.Denom, Amount: amount})
	}
	switch o.Op {
	case "add_wei":
		chain.BankKeeper.AddWei(ctx, from, uint256.MustFromDecimal(o.Wei))
	case "sub_wei":
		return chain.BankKeeper.SubWei(ctx, from, uint256.MustFromDecimal(o.Wei))
	case "send":
		return chain.BankKeeper.SendCoins(ctx, from, to, coins)
	case "mint":
		return chain.BankKeeper.MintCoins(ctx, evm.ModuleName, coins)
	case "burn":
		return chain.BankKeeper.BurnCoins(ctx, evm.ModuleName, coins)
	default:
		panic(o.Op)
	}
	return nil
}

func unhex(s string) []byte {
	b, err := hex.DecodeString(s)
	if err != nil {
		panic(err)
	}
	return b
}

func main() {
	count := flag.Int("random", 0, "write this many random messages and queries instead")
	seed := flag.Int64("seed", 1, "seed of the random cases")
	addresses := flag.Bool("addresses", false, "write address texts for addresses.json instead")
	flag.Parse()
	enc := json.NewEncoder(os.Stdout)
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	if *addresses {
		if err := enc.Encode(addressTexts(*count, *seed)); err != nil {
			panic(err)
		}
		return
	}
	// Branches read through to ctx, so use them before the steps change it.
	moduleCtx, _ := ctx.CacheContext()
	messages := moduleVectors(chain, moduleCtx, *count, *seed)
	if *count > 0 {
		if err := enc.Encode(map[string]any{"module": messages}); err != nil {
			panic(err)
		}
		return
	}
	genesisCtx, _ := ctx.CacheContext()
	genesis := genesisVector(chain, genesisCtx)
	module := hex.EncodeToString(chain.AccountKeeper.GetModuleAccount(ctx, evm.ModuleName).GetAddress())
	addr := func(b byte, n int) sdk.AccAddress {
		out := make(sdk.AccAddress, n)
		for i := range out {
			out[i] = b
		}
		return out
	}
	hx := func(a sdk.AccAddress) string { return hex.EncodeToString(a) }

	users := []sdk.AccAddress{addr(1, 20), addr(2, 20), addr(3, 32)}
	const unibi = "1000000000000"
	huge := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1)).String()
	one := func(d, a string) []coin { return []coin{{d, a}} }
	ops := []op{
		{Op: "mint", From: module, Coins: []coin{{"unibi", "5000000"}, {"utest", "900"}}},
		{Op: "send", From: module, To: hx(users[0]), Coins: []coin{{"unibi", "1000"}, {"utest", "30"}}},
		{Op: "send", From: module, To: hx(users[2]), Coins: one("unibi", "17")},
		{Op: "add_wei", From: hx(users[1]), Wei: "999999999999"},
		{Op: "add_wei", From: hx(users[1]), Wei: "1"},
		{Op: "add_wei", From: hx(users[1]), Wei: "0"},
		{Op: "sub_wei", From: hx(users[1]), Wei: "1"},
		{Op: "sub_wei", From: hx(users[1]), Wei: unibi},
		{Op: "sub_wei", From: hx(users[1]), Wei: "999999999999"},
		{Op: "sub_wei", From: hx(users[1]), Wei: "1"},
		{Op: "add_wei", From: hx(users[2]), Wei: "2500000000000"},
		{Op: "send", From: hx(users[0]), To: hx(users[0]), Coins: one("unibi", "1000")},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: one("unibi", "1001")},
		{Op: "send", From: hx(users[1]), To: hx(users[0]), Coins: one("utest", "1")},
		{Op: "send", From: hx(users[0]), To: hx(users[1])},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: []coin{{"utest", "1"}, {"unibi", "1"}}},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: []coin{{"unibi", "1"}, {"unibi", "1"}}},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: one("unibi", "0")},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: one("x", "1")},
		{Op: "send", From: hx(users[0]), To: hx(users[1]), Coins: []coin{{"unibi", "1"}, {"utest", "31"}}},
		{Op: "burn", From: module, Coins: one("unibi", "1")},
		{Op: "burn", From: module, Coins: one("unibi", "99999999")},
		// Over 256 bits, first in the balance and then only in the supply.
		{Op: "mint", From: module, Coins: one("uhuge", huge)},
		{Op: "mint", From: module, Coins: one("uhuge", "1")},
		{Op: "send", From: module, To: hx(users[0]), Coins: one("uhuge", huge)},
		{Op: "mint", From: module, Coins: one("uhuge", "1")},
	}
	rng := rand.New(rand.NewSource(4))
	for range 300 {
		a, b := hx(users[rng.Intn(3)]), hx(users[rng.Intn(3)])
		wei := fmt.Sprint(rng.Int63n([]int64{3, 1e12, 5e12, 4e14}[rng.Intn(4)]))
		n := fmt.Sprint(1 + rng.Int63n(400))
		ops = append(ops, []op{
			{Op: "add_wei", From: a, Wei: wei},
			{Op: "sub_wei", From: a, Wei: wei},
			{Op: "send", From: a, To: b, Coins: one("unibi", n)},
		}[rng.Intn(3)])
	}

	initial := dump(chain, ctx)
	before := initial
	steps := make([]step, 0, len(ops))
	for _, o := range ops {
		s := step{op: o}
		branch, write := ctx.WithEventManager(sdk.NewEventManager()).CacheContext()
		if err := o.apply(chain, branch); err != nil {
			s.Codespace, s.Code, s.Log = sdkioerrors.ABCIInfo(err, false)
			s.Delta = chain.BankKeeper.WeiBlockDelta(ctx).String()
			steps = append(steps, s)
			continue
		}
		for _, e := range branch.EventManager().Events() {
			out := event{Kind: e.Type, Attributes: [][2]string{}}
			for _, a := range e.Attributes {
				out.Attributes = append(out.Attributes, [2]string{a.Key, a.Value})
			}
			s.Events = append(s.Events, out)
		}
		after := dump(chain, branch)
		s.Changes = diff(before, after)
		s.Delta = chain.BankKeeper.WeiBlockDelta(branch).String()
		write()
		before = after
		steps = append(steps, s)
	}

	if err := enc.Encode(map[string]any{
		"initial": initial, "steps": steps, "module": messages,
		"genesis": genesis,
	}); err != nil {
		panic(err)
	}
}
