// Package testdata records what the Go staking keeper does at the end of each
// block on random stake changes, for the Rust contract to replay.
//
//	go test ./wasm-contracts/x-staking/testdata          # check end_block.json
//	go test ./wasm-contracts/x-staking/testdata -update  # rewrite it
package testdata

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"flag"
	"math/rand"
	"os"
	"testing"
	"time"

	sdkmath "github.com/NibiruChain/nibiru/v2/lib/third_party/cosmossdk/math"
	"github.com/stretchr/testify/require"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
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
	Height int64 `json:"height"`
	TimeNs int64 `json:"time_ns"`
	Ops    []obj `json:"ops"`
	// Protobuf cosmos.staking.v1beta1.ValidatorUpdates.
	Updates []byte `json:"updates"`
	Effects []obj  `json:"effects"`
	// See storeHash.
	Store []byte `json:"store"`
}

type scenario struct {
	UnbondingTimeNs int64   `json:"unbonding_time_ns"`
	Blocks          []block `json:"blocks"`
}

// storeHash covers every key and value that the contract also keeps.
func storeHash(store sdk.KVStore) []byte {
	hash := sha256.New()
	iter := store.Iterator(nil, nil)
	defer iter.Close()
	for ; iter.Valid(); iter.Next() {
		switch iter.Key()[0] {
		case types.UnbondingIndexKey[0], types.UnbondingTypeKey[0],
			types.HistoricalInfoKey[0], types.ValidatorUpdatesKey[0]:
			continue
		}
		// Index records have no value here. Wasm storage requires one.
		value := iter.Value()
		if len(value) == 0 {
			value = []byte{1}
		}
		for _, part := range [][]byte{iter.Key(), value} {
			hash.Write(binary.BigEndian.AppendUint32(nil, uint32(len(part))))
			hash.Write(part)
		}
	}
	return hash.Sum(nil)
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

func coin(amt sdk.Coins) obj {
	return obj{"denom": amt[0].Denom, "amount": amt[0].Amount.String()}
}

func (bank) SendCoinsFromModuleToModule(ctx sdk.Context, _, to string, amt sdk.Coins) error {
	trace(ctx, obj{"move_pool": obj{"to": to, "amount": coin(amt)}})
	return nil
}

func (bank) UndelegateCoinsFromModuleToAccount(ctx sdk.Context, _ string, to sdk.AccAddress, amt sdk.Coins) error {
	trace(ctx, obj{"undelegate_coins": obj{"delegator": to.String(), "amount": coin(amt)}})
	return nil
}

// No module acts when a validator begins to unbond, so that hook has no trace.
type hooks struct{ types.MultiStakingHooks }

func (hooks) AfterValidatorBonded(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	trace(ctx, obj{"hook": obj{"after_validator_bonded": obj{"validator": val.String(), "cons_addr": cons.String()}}})
	return nil
}

func (hooks) AfterValidatorRemoved(ctx sdk.Context, cons sdk.ConsAddress, val sdk.ValAddress) error {
	trace(ctx, obj{"hook": obj{"after_validator_removed": obj{"validator": val.String(), "cons_addr": cons.String()}}})
	return nil
}

func effects(t *testing.T, ctx sdk.Context) []obj {
	out := []obj{}
	for _, event := range ctx.EventManager().Events() {
		if event.Type == "trace" {
			var effect obj
			require.NoError(t, json.Unmarshal([]byte(event.Attributes[0].Value), &effect))
			out = append(out, effect)
			continue
		}
		attributes := [][2]string{}
		for _, a := range event.Attributes {
			attributes = append(attributes, [2]string{a.Key, a.Value})
		}
		out = append(out, obj{"event": obj{"type": event.Type, "attributes": attributes}})
	}
	return out
}

func run(t *testing.T, seed int64, blocks int, unbondingTime time.Duration) scenario {
	r := rand.New(rand.NewSource(seed))
	key := sdk.NewKVStoreKey(types.StoreKey)
	ctx := testutil.DefaultContextWithDB(t, key, sdk.NewTransientStoreKey("t")).Ctx
	k := keeper.NewKeeper(moduletestutil.MakeTestEncodingConfig().Codec, key, accounts{}, bank{}, authtypes.NewModuleAddress("gov").String())
	k.SetHooks(hooks{})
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
	}
	delegators := make([]sdk.AccAddress, 4)
	for i := range delegators {
		delegators[i] = make([]byte, 20)
		r.Read(delegators[i])
	}

	out := scenario{UnbondingTimeNs: int64(unbondingTime)}
	now := time.Unix(1_700_000_000, 0).UTC()
	for height := int64(1); height <= int64(blocks); height++ {
		now = now.Add(time.Duration(r.Int63n(int64(3 * time.Second))))
		ctx = ctx.WithBlockHeader(tmproto.Header{Height: height, Time: now}).
			WithEventManager(sdk.NewEventManager())
		b := block{Height: height, TimeNs: now.UnixNano(), Ops: []obj{}}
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
				var err error
				val, err = types.NewValidator(operator, pubkeys[i], types.Description{Moniker: "validator"})
				require.NoError(t, err)
			}
			delegator := delegators[r.Intn(len(delegators))]
			amount := sdkmath.NewInt(int64(r.Intn(3)) * 700)
			done := now.Add(unbondingTime)
			switch roll := r.Intn(12); {
			case roll == 0 && found && !val.Jailed:
				k.Jail(ctx, sdk.ConsAddress(pubkeys[i].Address()))
				b.Ops = append(b.Ops, obj{"jail": operator.String()})
			case roll <= 2 && val.Jailed:
				k.Unjail(ctx, sdk.ConsAddress(pubkeys[i].Address()))
				b.Ops = append(b.Ops, obj{"unjail": operator.String()})
			case roll <= 4:
				for range 1 + r.Intn(2) {
					ubd := k.SetUnbondingDelegationEntry(ctx, delegator, operator, height, done, amount)
					k.InsertUBDQueue(ctx, ubd, done)
					b.Ops = append(b.Ops, obj{"unbond": obj{
						"delegator": delegator.String(), "validator": operator.String(), "balance": amount.String(),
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
					"delegator": delegator.String(), "src": operator.String(), "dst": dst.String(),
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
					"operator": operator.String(), "consensus_pubkey": pubkeys[i].Key, "tokens": tokens.String(),
				}})
			}
		}

		updates := types.ValidatorUpdates{Updates: k.BlockValidatorUpdates(ctx)}
		var err error
		b.Updates, err = updates.Marshal()
		require.NoError(t, err)
		b.Effects = effects(t, ctx)
		b.Store = storeHash(ctx.KVStore(key))
		out.Blocks = append(out.Blocks, b)
	}
	return out
}

func TestEndBlockVectors(t *testing.T) {
	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("nibi", "nibipub")
	config.SetBech32PrefixForValidator("nibivaloper", "nibivaloperpub")
	config.SetBech32PrefixForConsensusNode("nibivalcons", "nibivalconspub")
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
