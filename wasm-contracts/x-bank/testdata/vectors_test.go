// Package testdata generates the vectors that compare x-bank with the Go bank
// keeper. Regenerate them from the repository root with:
//
//	X_BANK_WRITE_VECTORS=1 go test ./wasm-contracts/x-bank/testdata
//
// Without the variable, the test checks that the file is current.
package testdata

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/holiman/uint256"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/evm"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	bank "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	bankkeeper "github.com/NibiruChain/nibiru/v2/x/bank/keeper"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

type obj = map[string]any

type event struct {
	Type       string      `json:"type"`
	Attributes [][2]string `json:"attributes"`
}

type step struct {
	// Sender is set for an execute message and empty for a sudo message.
	Sender string  `json:"sender,omitempty"`
	Msg    obj     `json:"msg"`
	Ok     bool    `json:"ok"`
	Events []event `json:"events"`
}

type vectors struct {
	Policy  obj               `json:"policy"`
	Minters []obj             `json:"minters"`
	Initial map[string]string `json:"initial"`
	Steps   []step            `json:"steps"`
	Final   map[string]string `json:"final"`
}

type generator struct {
	*testing.T
	*rand.Rand
	app      *app.NibiruApp
	ctx      sdk.Context
	accounts []sdk.AccAddress
	denoms   []string
	steps    []step
}

func TestVectors(t *testing.T) {
	vectorFile, err := filepath.Abs("vectors.json")
	require.NoError(t, err)
	t.Chdir(t.TempDir()) // the app writes a data directory
	nibiru, ctx := testapp.NewNibiruTestAppAndContext()
	g := &generator{
		T: t, Rand: rand.New(rand.NewSource(14)), app: nibiru, ctx: ctx,
		denoms: []string{"erc20/0xAb", "tf/nibi1creator/gold", "unibi", "uusd"},
	}
	g.setup()
	out := vectors{
		Policy: g.policy(),
		Minters: []obj{{
			"name": evm.ModuleName,
			"minter": obj{
				"account": authtypes.NewModuleAddress(evm.ModuleName).String(),
				"denoms":  []string{"*"}, "mint": true, "burn": true,
			},
		}},
		Initial: g.records(),
	}
	for i := 0; i < 600; i++ {
		g.randomStep()
	}
	out.Steps, out.Final = g.steps, g.records()

	got, err := json.MarshalIndent(out, "", " ")
	require.NoError(t, err)
	got = append(got, '\n')
	if os.Getenv("X_BANK_WRITE_VECTORS") != "" {
		require.NoError(t, os.WriteFile(vectorFile, got, 0o644))
		return
	}
	want, err := os.ReadFile(vectorFile)
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, got), "vectors.json is out of date")
}

func (g *generator) setup() {
	// The test app funds a sender with a random key. Move its coins to a fixed
	// address, so every run writes the same vectors.
	for _, balance := range g.app.BankKeeper.GetAccountsBalances(g.ctx) {
		sender := balance.GetAddress()
		if _, ok := g.app.AccountKeeper.GetAccount(g.ctx, sender).(authtypes.ModuleAccountI); !ok {
			fixed := sdk.AccAddress(bytes.Repeat([]byte{6}, 20))
			require.NoError(g, g.app.BankKeeper.SendCoins(g.ctx, sender, fixed, balance.Coins))
		}
	}
	for i := byte(1); i <= 5; i++ {
		// The last two are 32-byte contract addresses. One ends in 0xff.
		size := 20
		if i > 3 {
			size = 32
		}
		addr := bytes.Repeat([]byte{i}, size)
		if i == 5 {
			addr[size-1] = 0xff
		}
		g.accounts = append(g.accounts, addr)
		coins := sdk.Coins{}
		for _, denom := range g.denoms {
			coins = coins.Add(sdk.NewInt64Coin(denom, 5_000))
		}
		require.NoError(g, testapp.FundAccount(g.app.BankKeeper, g.ctx, addr, coins))
	}
	g.app.BankKeeper.SetSendEnabled(g.ctx, "uusd", false)
	for i, addr := range g.accounts {
		g.app.BankKeeper.AddWei(g.ctx, addr, uint256.NewInt(uint64(i)*250_000_000_000))
	}
}

func (g *generator) policy() obj {
	k := g.app.BankKeeper
	blocked := []string{}
	for addr, on := range k.GetBlockedAddresses() {
		if on {
			blocked = append(blocked, addr)
		}
	}
	sort.Strings(blocked)
	enabled := map[string]bool{}
	for _, entry := range k.GetAllSendEnabledEntries(g.ctx) {
		enabled[entry.Denom] = entry.Enabled
	}
	return obj{
		"authority":            k.GetAuthority(),
		"default_send_enabled": k.GetParams(g.ctx).DefaultSendEnabled,
		"send_enabled":         enabled,
		"blocked":              blocked,
	}
}

// records dumps every bank record that the contract stores under the same key.
func (g *generator) records() map[string]string {
	out := map[string]string{}
	keys := g.app.GetStoreKeys()
	at := slices.IndexFunc(keys, func(key storetypes.StoreKey) bool {
		return key.Name() == bank.StoreKey
	})
	iter := g.ctx.KVStore(keys[at]).Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		switch iter.Key()[0] {
		case bank.SendEnabledPrefix[0], bank.ParamsKey[0]:
		default:
			out[hex.EncodeToString(iter.Key())] = hex.EncodeToString(iter.Value())
		}
	}
	return out
}

func (g *generator) account() sdk.AccAddress {
	return g.accounts[g.Intn(len(g.accounts))]
}

// coins picks up to three denoms. Some amounts exceed every balance.
func (g *generator) coins() sdk.Coins {
	coins := sdk.Coins{}
	for i := g.Intn(3); i >= 0; i-- {
		amount := []int64{1, 40, 900, 2_600, 9_000}[g.Intn(5)]
		denom := g.denoms[g.Intn(len(g.denoms))]
		coins = coins.Add(sdk.NewInt64Coin(denom, amount+g.Int63n(7)))
	}
	return coins
}

func coinsJSON(coins sdk.Coins) []obj {
	out := []obj{}
	for _, coin := range coins {
		out = append(out, obj{"denom": coin.Denom, "amount": coin.Amount.String()})
	}
	return out
}

// apply runs one operation on the Go keeper and records what it did.
func (g *generator) apply(sender string, msg obj, run func(sdk.Context) error) {
	ctx, commit := g.ctx.CacheContext()
	ctx = ctx.WithEventManager(sdk.NewEventManager())
	err := run(ctx)
	s := step{Sender: sender, Msg: msg, Ok: err == nil, Events: []event{}}
	if err == nil {
		commit()
		for _, ev := range ctx.EventManager().Events() {
			e := event{Type: ev.Type, Attributes: [][2]string{}}
			for _, attr := range ev.Attributes {
				e.Attributes = append(e.Attributes, [2]string{attr.Key, attr.Value})
			}
			s.Events = append(s.Events, e)
		}
	}
	g.steps = append(g.steps, s)
}

func (g *generator) randomStep() {
	k := g.app.BankKeeper
	from, to, coins := g.account(), g.account(), g.coins()
	amount := coinsJSON(coins)
	server := bankkeeper.NewMsgServerImpl(k)
	evmModule := authtypes.NewModuleAddress(evm.ModuleName)
	if g.Intn(12) == 0 {
		to = evmModule // blocked
	}

	switch g.Intn(14) {
	case 0, 1:
		msg := obj{"from": from.String(), "to": to.String(), "amount": amount}
		g.apply("", obj{"send": msg}, func(ctx sdk.Context) error {
			_, err := server.Send(sdk.WrapSDKContext(ctx), bank.NewMsgSend(from, to, coins))
			return err
		})
	case 2:
		second, more := g.account(), g.coins()
		msg := obj{
			"from": from.String(),
			"outputs": []obj{
				{"to": to.String(), "amount": amount},
				{"to": second.String(), "amount": coinsJSON(more)},
			},
		}
		g.apply("", obj{"multi_send": msg}, func(ctx sdk.Context) error {
			_, err := server.MultiSend(sdk.WrapSDKContext(ctx), bank.NewMsgMultiSend(
				[]bank.Input{bank.NewInput(from, coins.Add(more...))},
				[]bank.Output{bank.NewOutput(to, coins), bank.NewOutput(second, more)},
			))
			return err
		})
	case 3:
		msg := obj{"from": from.String(), "contract": to.String(), "amount": amount}
		g.apply("", obj{"attach_funds": msg}, func(ctx sdk.Context) error {
			return wasmkeeper.NewBankCoinTransferrer(k).TransferCoins(ctx, from, to, coins)
		})
	case 4, 5:
		msg := obj{"payer": from.String(), "amount": amount}
		g.apply("", obj{"pay_fee": msg}, func(ctx sdk.Context) error {
			return k.SendCoinsFromAccountToModule(ctx, from, authtypes.FeeCollectorName, coins)
		})
	case 6:
		msg := obj{"from": from.String(), "to": evmModule.String(), "amount": amount}
		g.apply("", obj{"transfer": msg}, func(ctx sdk.Context) error {
			return k.SendCoinsFromAccountToModule(ctx, from, evm.ModuleName, coins)
		})
	case 7:
		msg := obj{"from": evmModule.String(), "to": to.String(), "amount": amount}
		g.apply("", obj{"pay_out": msg}, func(ctx sdk.Context) error {
			return k.SendCoinsFromModuleToAccount(ctx, evm.ModuleName, to, coins)
		})
	case 8:
		g.delegation(from, coins)
	case 9:
		msg := obj{"minter": evm.ModuleName, "amount": amount, "to": nil}
		pay := g.Intn(2) == 0
		if pay {
			msg["to"] = to.String()
		}
		g.apply("", obj{"mint": msg}, func(ctx sdk.Context) error {
			if err := k.MintCoins(ctx, evm.ModuleName, coins); err != nil || !pay {
				return err
			}
			return k.SendCoinsFromModuleToAccount(ctx, evm.ModuleName, to, coins)
		})
	case 10:
		msg := obj{"minter": evm.ModuleName, "amount": amount, "from": nil}
		collect := g.Intn(3) > 0
		if collect {
			msg["from"] = from.String()
		}
		g.apply("", obj{"burn": msg}, func(ctx sdk.Context) error {
			if collect {
				if err := k.SendCoinsFromAccountToModule(ctx, from, evm.ModuleName, coins); err != nil {
					return err
				}
			}
			return k.BurnCoins(ctx, evm.ModuleName, coins)
		})
	case 11, 12:
		g.wei()
	case 13:
		g.rules()
	}
}

func (g *generator) delegation(from sdk.AccAddress, coins sdk.Coins) {
	k := g.app.BankKeeper
	pool := authtypes.NewModuleAddress(stakingtypes.BondedPoolName)
	msg := obj{"pool": pool.String(), "delegator": from.String(), "amount": coinsJSON(coins)}
	if g.Intn(3) == 0 {
		g.apply("", obj{"undelegate": msg}, func(ctx sdk.Context) error {
			return k.UndelegateCoinsFromModuleToAccount(ctx, stakingtypes.BondedPoolName, from, coins)
		})
	} else {
		g.apply("", obj{"delegate": msg}, func(ctx sdk.Context) error {
			return k.DelegateCoinsFromAccountToModule(ctx, from, stakingtypes.BondedPoolName, coins)
		})
	}
	// Go prints the pool's account record here, and the contract its address.
	for _, ev := range g.steps[len(g.steps)-1].Events {
		if ev.Type == bank.EventTypeWeiChange {
			ev.Attributes[1][1] = pool.String() + ", " + from.String()
		}
	}
}

func (g *generator) wei() {
	k := g.app.BankKeeper
	type change struct {
		addr sdk.AccAddress
		wei  *uint256.Int
		add  bool
	}
	changes, list := []change{}, []obj{}
	for i := g.Intn(3); i >= 0; i-- {
		c := change{g.account(), new(uint256.Int), g.Intn(2) == 0}
		switch g.Intn(6) {
		case 0:
			c.wei.SetUint64(uint64(g.Intn(2))) // zero is a no-op
		case 1:
			c.wei.SetUint64(999_999_999_999)
		case 2:
			c.wei.SetUint64(uint64(1+g.Intn(3)) * 1_000_000_000_000)
		case 3:
			c.wei.SetUint64(9_000_000_000_000_000 + g.Uint64()%1_000)
		default:
			c.wei.SetUint64(g.Uint64() % 3_000_000_000_000)
		}
		name := "sub"
		if c.add {
			name = "add"
		}
		changes = append(changes, c)
		list = append(list, obj{name: obj{"address": c.addr.String(), "wei": c.wei.Dec()}})
	}
	g.apply("", obj{"change_wei": obj{"changes": list}}, func(ctx sdk.Context) error {
		for _, c := range changes {
			if c.add {
				k.AddWei(ctx, c.addr, c.wei)
			} else if err := k.SubWei(ctx, c.addr, c.wei); err != nil {
				return err
			}
		}
		return nil
	})
}

// rules changes send restrictions or metadata.
func (g *generator) rules() {
	k := g.app.BankKeeper
	denom := g.denoms[g.Intn(len(g.denoms))]
	sender := k.GetAuthority()
	if g.Intn(4) == 0 {
		sender = g.account().String()
	}
	server := bankkeeper.NewMsgServerImpl(k)
	switch g.Intn(3) {
	case 0:
		enabled := g.Intn(3) > 0
		g.apply(sender, obj{"set_default_send_enabled": obj{"enabled": enabled}}, func(ctx sdk.Context) error {
			_, err := server.UpdateParams(sdk.WrapSDKContext(ctx), &bank.MsgUpdateParams{
				Authority: sender, Params: bank.NewParams(enabled),
			})
			return err
		})
	case 1:
		enabled, reset := g.Intn(3) > 0, []string{"uusd"}
		msg := obj{"send_enabled": []obj{{"denom": denom, "enabled": enabled}}, "use_default_for": reset}
		g.apply(sender, obj{"set_send_enabled": msg}, func(ctx sdk.Context) error {
			_, err := server.SetSendEnabled(sdk.WrapSDKContext(ctx), bank.NewMsgSetSendEnabled(
				sender, []*bank.SendEnabled{bank.NewSendEnabled(denom, enabled)}, reset,
			))
			return err
		})
	case 2:
		name, display := fmt.Sprintf("Coin %d", g.Intn(100)), strings.ToUpper(denom)
		msg := obj{
			"description": "A coin", "base": denom, "display": display,
			"name": name, "symbol": "COIN", "uri": "", "uri_hash": "",
			"denom_units": []obj{
				{"denom": denom, "exponent": 0, "aliases": []string{}},
				{"denom": display, "exponent": 6, "aliases": []string{"big"}},
			},
		}
		g.apply("", obj{"set_metadata": obj{"metadata": msg}}, func(ctx sdk.Context) error {
			k.SetDenomMetaData(ctx, bank.Metadata{
				Description: "A coin", Base: denom, Display: display, Name: name, Symbol: "COIN",
				DenomUnits: []*bank.DenomUnit{
					{Denom: denom},
					{Denom: display, Exponent: 6, Aliases: []string{"big"}},
				},
			})
			return nil
		})
	}
}
