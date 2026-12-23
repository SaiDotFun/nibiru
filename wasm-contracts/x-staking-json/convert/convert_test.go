package convert

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/ed25519"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

func TestMain(m *testing.M) {
	config := sdk.GetConfig()
	config.SetBech32PrefixForAccount("nibi", "nibipub")
	config.SetBech32PrefixForValidator("nibivaloper", "nibivaloperpub")
	config.SetBech32PrefixForConsensusNode("nibivalcons", "nibivalconspub")
	os.Exit(m.Run())
}

// TestMatchesTheContract converts a store that x-staking wrote in the Go format
// and compares it with what x-staking-json wrote after the same calls.
func TestMatchesTheContract(t *testing.T) {
	bz, err := os.ReadFile("../testdata/stores.json")
	require.NoError(t, err)
	var stores struct {
		Protobuf [][2][]byte `json:"protobuf"`
		JSON     [][2][]byte `json:"json"`
	}
	require.NoError(t, json.Unmarshal(bz, &stores))

	want := map[string]string{}
	for _, r := range stores.JSON {
		want[string(r[0])] = string(r[1])
	}
	got := map[string]string{}
	kinds := map[byte]bool{}
	for _, r := range stores.Protobuf {
		key, value, err := ToJSON(r[0], r[1])
		require.NoError(t, err)
		got[string(key)] = string(value)
		kinds[r[0][0]] = true

		// The Go module gets back what it stored.
		goKey, goValue, err := FromJSON(key, value)
		require.NoError(t, err)
		require.Equal(t, r[0], goKey)
		if _, index := indexes[r[0][0]]; !index {
			require.Equal(t, r[1], goValue, "%x", r[0])
		}
	}
	require.Equal(t, want, got)
	require.Len(t, kinds, 16, "the test data should have every kind of record")
}

func TestRejectsWhatTheContractCannotKeep(t *testing.T) {
	operator := sdk.ValAddress(make([]byte, 20))
	good, err := types.NewValidator(operator, ed25519.GenPrivKeyFromSecret([]byte("x")).PubKey(), types.Description{Moniker: "ok"})
	require.NoError(t, err)
	key := types.GetValidatorKey(operator)
	try := func(change func(*types.Validator)) error {
		v := good
		change(&v)
		bz, err := v.Marshal()
		require.NoError(t, err)
		_, _, err = ToJSON(key, bz)
		return err
	}
	require.NoError(t, try(func(*types.Validator) {}))
	require.ErrorContains(t, try(func(v *types.Validator) { v.Description.Details = "\xff" }), "UTF-8")
	require.ErrorContains(t, try(func(v *types.Validator) { v.UnbondingOnHoldRefCount = 1 }), "hold")
	require.ErrorContains(t, try(func(v *types.Validator) { v.Commission.UpdateTime = time.Time{} }), "out of range")
	require.ErrorContains(t, try(func(v *types.Validator) { v.Tokens = sdkmath.NewIntWithDecimal(1, 40) }), "out of range")
	require.ErrorContains(t, try(func(v *types.Validator) { v.OperatorAddress = sdk.ValAddress("other").String() }), "key")

	other, err := types.NewValidator(operator, secp256k1.GenPrivKeyFromSecret([]byte("x")).PubKey(), types.Description{Moniker: "ok"})
	require.NoError(t, err)
	bz, err := other.Marshal()
	require.NoError(t, err)
	_, _, err = ToJSON(key, bz)
	require.ErrorContains(t, err, "ed25519")

	d := types.NewDelegation(sdk.AccAddress("delegator"), operator, sdk.OneDec())
	bz, err = d.Marshal()
	require.NoError(t, err)
	_, _, err = ToJSON(types.GetDelegationKey(sdk.AccAddress("another"), operator), bz)
	require.ErrorContains(t, err, "the key has")
	_, _, err = ToJSON([]byte{0x99}, nil)
	require.ErrorContains(t, err, "unknown")
}

// delegationStore yields delegations as they are on mainnet: account addresses
// of 20 bytes, about a hundred validators, and shares of 25 digits.
func delegationStore(n int) (keys, values [][]byte) {
	r := rand.New(rand.NewSource(1))
	operators := make([]sdk.ValAddress, 100)
	for i := range operators {
		operators[i] = make([]byte, 20)
		r.Read(operators[i])
	}
	for range n {
		delegator := make(sdk.AccAddress, 20)
		r.Read(delegator)
		operator := operators[r.Intn(len(operators))]
		d := types.NewDelegation(delegator, operator, sdk.NewDec(1+r.Int63n(10_000_000)))
		bz, err := d.Marshal()
		if err != nil {
			panic(err)
		}
		keys = append(keys, types.GetDelegationKey(delegator, operator))
		values = append(values, bz)
	}
	return keys, values
}

func BenchmarkToJSON(b *testing.B) {
	keys, values := delegationStore(100_000)
	b.ResetTimer()
	for i := range b.N {
		if _, _, err := ToJSON(keys[i%len(keys)], values[i%len(keys)]); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkFromJSON(b *testing.B) {
	keys, values := delegationStore(100_000)
	for i := range keys {
		var err error
		if keys[i], values[i], err = ToJSON(keys[i], values[i]); err != nil {
			b.Fatal(err)
		}
	}
	b.ResetTimer()
	for i := range b.N {
		if _, _, err := FromJSON(keys[i%len(keys)], values[i%len(keys)]); err != nil {
			b.Fatal(err)
		}
	}
}

// TestRecordSizes prints average bytes per record for COMPARISON.md.
func TestRecordSizes(t *testing.T) {
	bz, err := os.ReadFile("../testdata/stores.json")
	require.NoError(t, err)
	var stores struct {
		Protobuf [][2][]byte `json:"protobuf"`
	}
	require.NoError(t, json.Unmarshal(bz, &stores))
	type sum struct{ count, goKey, goValue, key, value int }
	sums := map[byte]*sum{}
	for _, r := range stores.Protobuf {
		key, value, err := ToJSON(r[0], r[1])
		require.NoError(t, err)
		s := sums[r[0][0]]
		if s == nil {
			s = &sum{}
			sums[r[0][0]] = s
		}
		s.count++
		s.goKey += len(r[0])
		s.goValue += len(r[1])
		s.key += len(key)
		s.value += len(value)
	}
	for prefix := range 256 {
		if s := sums[byte(prefix)]; s != nil {
			t.Log(fmt.Sprintf("0x%02x n=%d go %d+%d json %d+%d", prefix, s.count,
				s.goKey/s.count, s.goValue/s.count, s.key/s.count, s.value/s.count))
		}
	}
}
