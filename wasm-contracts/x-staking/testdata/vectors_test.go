// Package testdata records what the Go staking keeper does at the end of each
// block on random stake changes, for the Rust contract to replay.
//
//	go test ./wasm-contracts/x-staking/testdata          # check end_block.json
//	go test ./wasm-contracts/x-staking/testdata -update  # rewrite it
package testdata

import (
	"bytes"
	"encoding/json"
	"flag"
	"math/rand"
	"os"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

var (
	update = flag.Bool("update", false, "rewrite end_block.json")
	blocks = flag.Int("blocks", 80, "blocks per scenario")
)

type obj = map[string]any

type block struct {
	Height     uint64 `json:"height"`
	TimeNs     int64  `json:"time_ns"`
	Ops        []obj  `json:"ops"`
	Updates    []obj  `json:"updates"`
	Effects    []obj  `json:"effects"`
	TotalPower uint64 `json:"total_power"`
}

type scenario struct {
	UnbondingTimeNs int64   `json:"unbonding_time_ns"`
	Blocks          []block `json:"blocks"`
	Validators      []obj   `json:"validators"`
	Unbondings      []obj   `json:"unbondings"`
	Redelegations   []obj   `json:"redelegations"`
}

// trace stores an effect as an event, so that hooks, bank calls and the
// keeper's own events keep their order.
func trace(ctx sdk.Context, effect obj) {
	bz, err := json.Marshal(effect)
	if err != nil {
		panic(err)
	}
	ctx.EventManager().EmitEvent(sdk.NewEvent("trace", sdk.NewAttribute("effect", string(bz))))
}

type accounts struct{ types.AccountKeeper }

func (accounts) GetModuleAddress(name string) sdk.AccAddress {
	return authtypes.NewModuleAddress(name)
}

type bank struct{ types.BankKeeper }

func (bank) SendCoinsFromModuleToModule(ctx sdk.Context, from, _ string, amt sdk.Coins) error {
	name := "move_to_bonded"
	if from == types.BondedPoolName {
		name = "move_to_not_bonded"
	}
	trace(ctx, obj{name: obj{"amount": amt[0].Amount.String()}})
	return nil
}

func (bank) UndelegateCoinsFromModuleToAccount(ctx sdk.Context, _ string, to sdk.AccAddress, amt sdk.Coins) error {
	trace(ctx, obj{"pay_unbonding": obj{"delegator": to.Bytes(), "amount": amt[0].Amount.String()}})
	return nil
}

type hooks struct {
	types.MultiStakingHooks
	pubkeys map[string][]byte
}

func (h hooks) record(ctx sdk.Context, name string, cons sdk.ConsAddress, val sdk.ValAddress) error {
	trace(ctx, obj{name: obj{"operator": val.Bytes(), "consensus_pubkey": h.pubkeys[string(cons)]}})
	return nil
}

func (h hooks) AfterValidatorBonded(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	return h.record(ctx, "validator_bonded", cons, val)
}

func (h hooks) AfterValidatorBeginUnbonding(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	return h.record(ctx, "validator_began_unbonding", cons, val)
}

func (h hooks) AfterValidatorRemoved(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	return h.record(ctx, "validator_removed", cons, val)
}

func effects(t *testing.T, ctx sdk.Context) []obj {
	out := []obj{}
	for _, event := range ctx.EventManager().Events() {
		attr := map[string]string{}
		for _, a := range event.Attributes {
			attr[a.Key] = a.Value
		}
		amount := func() string {
			coins, err := sdk.ParseCoinsNormalized(attr["amount"])
			require.NoError(t, err)
			return coins.AmountOf(sdk.DefaultBondDenom).String()
		}
		val := func(key string) []byte {
			addr, err := sdk.ValAddressFromBech32(attr[key])
			require.NoError(t, err)
			return addr
		}
		del := func() []byte { return sdk.MustAccAddressFromBech32(attr["delegator"]) }
		switch event.Type {
		case "trace":
			var effect obj
			require.NoError(t, json.Unmarshal([]byte(attr["effect"]), &effect))
			out = append(out, effect)
		case types.EventTypeCompleteUnbonding:
			out = append(out, obj{"unbonding_completed": obj{
				"delegator": del(), "validator": val("validator"), "amount": amount(),
			}})
		case types.EventTypeCompleteRedelegation:
			out = append(out, obj{"redelegation_completed": obj{
				"delegator": del(), "src_validator": val("source_validator"),
				"dst_validator": val("destination_validator"), "amount": amount(),
			}})
		}
	}
	return out
}

func run(t *testing.T, seed int64, blocks int, unbondingTime time.Duration) scenario {
	r := rand.New(rand.NewSource(seed))
	key := sdk.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, sdk.NewTransientStoreKey("t")).Ctx
	k := keeper.NewKeeper(moduletestutil.MakeTestEncodingConfig().Codec, key, accounts{}, bank{}, authtypes.NewModuleAddress("gov").String())
	h := hooks{pubkeys: map[string][]byte{}}
	k.SetHooks(h)
	params := types.DefaultParams()
	params.UnbondingTime = unbondingTime
	params.MaxValidators = 5

	var operators []sdk.ValAddress
	var pubkeys []*ed25519.PubKey
	for i := range 14 {
		// Contracts can run validators too, and their addresses have 32 bytes.
		size := 20
		if i%5 == 4 {
			size = 32
		}
		operator := make([]byte, size)
		r.Read(operator)
		secret := make([]byte, 32)
		r.Read(secret)
		pubkey := ed25519.GenPrivKeyFromSecret(secret).PubKey().(*ed25519.PubKey)
		operators = append(operators, operator)
		pubkeys = append(pubkeys, pubkey)
		h.pubkeys[string(pubkey.Address())] = pubkey.Key
	}
	delegators := make([]sdk.AccAddress, 4)
	for i := range delegators {
		delegators[i] = make([]byte, 20)
		r.Read(delegators[i])
	}

	out := scenario{UnbondingTimeNs: int64(unbondingTime), Unbondings: []obj{}, Redelegations: []obj{}}
	now := time.Unix(1_700_000_000, 0).UTC()
	for height := int64(1); height <= int64(blocks); height++ {
		now = now.Add(time.Duration(r.Int63n(int64(3 * time.Second))))
		ctx = ctx.WithBlockHeader(tmproto.Header{Height: height, Time: now}).
			WithEventManager(sdk.NewEventManager())
		b := block{Height: uint64(height), TimeNs: now.UnixNano(), Ops: []obj{}}
		if r.Intn(8) == 0 {
			params.MaxValidators = uint32(1 + r.Intn(9))
		}
		require.NoError(t, k.SetParams(ctx, params))
		b.Ops = append(b.Ops, obj{"max_validators": params.MaxValidators})

		// Some blocks change nothing.
		for range r.Intn(6) {
			i := r.Intn(len(operators))
			operator := operators[i]
			val, found := k.GetValidator(ctx, operator)
			if !found {
				pk, err := codectypes.NewAnyWithValue(pubkeys[i])
				require.NoError(t, err)
				val = types.Validator{
					OperatorAddress: operator.String(), ConsensusPubkey: pk,
					Status: types.Unbonded, Tokens: sdkmath.ZeroInt(),
					DelegatorShares: sdk.ZeroDec(), MinSelfDelegation: sdkmath.OneInt(),
				}
			}
			delegator := delegators[r.Intn(len(delegators))]
			amount := sdkmath.NewInt(int64(r.Intn(3)) * 700)
			done := now.Add(unbondingTime)
			switch roll := r.Intn(12); {
			case roll == 0 && found && !val.Jailed:
				k.Jail(ctx, sdk.ConsAddress(pubkeys[i].Address()))
				b.Ops = append(b.Ops, obj{"jail": operator.Bytes()})
			case roll <= 2 && val.Jailed:
				k.Unjail(ctx, sdk.ConsAddress(pubkeys[i].Address()))
				b.Ops = append(b.Ops, obj{"unjail": operator.Bytes()})
			case roll <= 4:
				for range 1 + r.Intn(2) {
					ubd := k.SetUnbondingDelegationEntry(ctx, delegator, operator, height, done, amount)
					k.InsertUBDQueue(ctx, ubd, done)
					b.Ops = append(b.Ops, obj{"unbond": obj{
						"delegator": delegator.Bytes(), "validator": operator.Bytes(), "balance": amount.String(),
					}})
				}
			case roll <= 6:
				dst := operators[(i+1)%len(operators)]
				// Redelegating away from an unbonding validator ends sooner.
				if r.Intn(2) == 0 {
					done = now.Add(unbondingTime / 2)
				}
				red := k.SetRedelegationEntry(ctx, delegator, operator, dst, height, done, amount, sdk.OneDec(), sdk.OneDec())
				k.InsertRedelegationQueue(ctx, red, done)
				b.Ops = append(b.Ops, obj{"redelegate": obj{
					"delegator": delegator.Bytes(), "src": operator.Bytes(), "dst": dst.Bytes(),
					"done_ns": done.UnixNano(), "balance": amount.String(),
				}})
			default:
				// Few distinct powers, so ties and zero power are common.
				tokens := sdkmath.NewInt(r.Int63n(8)*1_000_000 + r.Int63n(2)*999_999)
				if r.Intn(6) == 0 {
					tokens = sdkmath.ZeroInt()
				}
				k.DeleteValidatorByPowerIndex(ctx, val)
				val.Tokens, val.DelegatorShares = tokens, sdk.NewDecFromInt(tokens)
				k.SetValidator(ctx, val)
				require.NoError(t, k.SetValidatorByConsAddr(ctx, val))
				k.SetValidatorByPowerIndex(ctx, val)
				b.Ops = append(b.Ops, obj{"set_stake": obj{
					"operator": operator.Bytes(), "consensus_pubkey": pubkeys[i].Key, "tokens": tokens.String(),
				}})
			}
		}

		b.Updates = []obj{}
		for _, u := range k.BlockValidatorUpdates(ctx) {
			b.Updates = append(b.Updates, obj{"consensus_pubkey": u.PubKey.GetEd25519(), "power": u.Power})
		}
		b.Effects = effects(t, ctx)
		b.TotalPower = k.GetLastTotalPower(ctx).Uint64()
		out.Blocks = append(out.Blocks, b)
	}

	for _, val := range k.GetAllValidators(ctx) {
		out.Validators = append(out.Validators, obj{
			"operator": val.GetOperator().Bytes(), "status": map[types.BondStatus]string{
				types.Unbonded: "unbonded", types.Unbonding: "unbonding", types.Bonded: "bonded",
			}[val.Status],
			"jailed": val.Jailed, "tokens": val.Tokens.String(),
			"last_power": k.GetLastValidatorPower(ctx, val.GetOperator()),
		})
	}
	k.IterateUnbondingDelegations(ctx, func(_ int64, ubd types.UnbondingDelegation) bool {
		entries := []obj{}
		for _, e := range ubd.Entries {
			entries = append(entries, obj{"id": e.UnbondingId, "balance": e.Balance.String()})
		}
		val, err := sdk.ValAddressFromBech32(ubd.ValidatorAddress)
		require.NoError(t, err)
		out.Unbondings = append(out.Unbondings, obj{
			"delegator": sdk.MustAccAddressFromBech32(ubd.DelegatorAddress).Bytes(),
			"validator": val.Bytes(), "entries": entries,
		})
		return false
	})
	k.IterateRedelegations(ctx, func(_ int64, red types.Redelegation) bool {
		entries := []obj{}
		for _, e := range red.Entries {
			entries = append(entries, obj{"id": e.UnbondingId, "balance": e.InitialBalance.String()})
		}
		src, err := sdk.ValAddressFromBech32(red.ValidatorSrcAddress)
		require.NoError(t, err)
		dst, err := sdk.ValAddressFromBech32(red.ValidatorDstAddress)
		require.NoError(t, err)
		out.Redelegations = append(out.Redelegations, obj{
			"delegator": sdk.MustAccAddressFromBech32(red.DelegatorAddress).Bytes(),
			"src":       src.Bytes(), "dst": dst.Bytes(), "entries": entries,
		})
		return false
	})
	return out
}

func TestEndBlockVectors(t *testing.T) {
	var buf bytes.Buffer
	encoder := json.NewEncoder(&buf)
	for seed, unbondingTime := range []time.Duration{
		12 * time.Second, 30 * time.Second, 1, 3 * time.Second,
	} {
		// One scenario per line.
		require.NoError(t, encoder.Encode(run(t, int64(seed), *blocks, unbondingTime)))
	}
	if *update {
		require.NoError(t, os.WriteFile("end_block.json", buf.Bytes(), 0o644))
		return
	}
	want, err := os.ReadFile("end_block.json")
	require.NoError(t, err)
	require.True(t, bytes.Equal(want, buf.Bytes()), "the keeper changed: rerun with -update")
}
