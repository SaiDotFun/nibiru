package app_test

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"os"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	slashing "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	staking "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
	"github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
)

// Build the guest with the instructions in wasm-contracts/ext-raw-fixture.
func moduleReader(t testing.TB) (*app.NibiruApp, sdk.Context, sdk.AccAddress, func(sdk.Context, []byte) ([]byte, error)) {
	t.Helper()
	code, err := os.ReadFile("testdata/ext_raw_fixture.wasm")
	require.NoError(t, err)
	chain, ctx := testapp.NewNibiruTestAppAndContext()
	owner := sdk.MustAccAddressFromBech32(testutil.ADDR_SUDO_ROOT)
	gov := keeper.NewGovPermissionKeeper(&chain.WasmKeeper)
	id, _, err := gov.Create(ctx, owner, code, nil)
	require.NoError(t, err)
	require.NoError(t, gov.PinCode(ctx, id))
	addr, _, err := gov.Instantiate(ctx, id, owner, nil, []byte("{}"), "module-reader", nil)
	require.NoError(t, err)
	return chain, ctx, addr, func(c sdk.Context, msg []byte) ([]byte, error) { return chain.WasmKeeper.QuerySmart(c, addr, msg) }
}

func TestModuleKVContract(t *testing.T) {
	chain, ctx, addr, query := moduleReader(t)
	dels := chain.StakingKeeper.GetAllDelegations(ctx)
	require.NotEmpty(t, dels)
	d := dels[0]
	validator, ok := chain.StakingKeeper.GetValidator(ctx, d.GetValidatorAddr())
	require.True(t, ok)
	cons, err := validator.GetConsAddr()
	require.NoError(t, err)
	info := slashing.ValidatorSigningInfo{Address: cons.String(), MissedBlocksCounter: 42}
	ctx.KVStore(chain.UnsafeFindStoreKey(slashing.StoreKey)).Set(slashing.ValidatorSigningInfoKey(cons), chain.AppCodec().MustMarshal(&info))
	coins := sdk.NewCoins(sdk.NewInt64Coin("unibi", 71))
	require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, d.GetDelegatorAddr(), coins))
	msg, err := json.Marshal(map[string]any{"mixed": map[string]string{"account": d.DelegatorAddress, "operator": d.ValidatorAddress, "consensus": cons.String()}})
	require.NoError(t, err)
	out, err := query(ctx, msg)
	require.NoError(t, err)
	require.NoError(t, chain.WasmKeeper.RegisterXContract(ctx, "x/reader", addr))
	registered, err := query(ctx, msg)
	require.NoError(t, err)
	require.Equal(t, out, registered)
	var fields []string
	require.NoError(t, json.Unmarshal(out, &fields))
	require.Equal(t, []string{
		chain.BankKeeper.GetBalance(ctx, d.GetDelegatorAddr(), "unibi").Amount.String(),
		chain.BankKeeper.GetSupply(ctx, "unibi").Amount.String(),
		validator.Tokens.String(), d.Shares.BigInt().String(), "42",
	}, fields)

	// Neither value fits beside the other. The guest must resume at key two.
	store := ctx.KVStore(chain.UnsafeFindStoreKey(staking.StoreKey))
	keys := [][]byte{[]byte("first"), []byte("second"), []byte("missing")}
	store.Set(keys[0], bytes.Repeat([]byte{1}, 600000))
	store.Set(keys[1], bytes.Repeat([]byte{2}, 600001))
	msg, err = json.Marshal(map[string]any{"sizes": map[string]any{"keys": keys}})
	require.NoError(t, err)
	out, err = query(ctx, msg)
	require.NoError(t, err)
	require.JSONEq(t, "[600000,600001,null]", string(out))
}

func balanceBatch(t testing.TB, count int) (func() ([]byte, error), []byte) {
	chain, ctx, _, query := moduleReader(t)
	addresses := make([]string, count)
	amounts := make([]string, count)
	for i := range addresses {
		addr := make(sdk.AccAddress, 20)
		binary.BigEndian.PutUint64(addr[12:], uint64(i+10000))
		addresses[i] = addr.String()
		amounts[i] = strconv.Itoa(i + 1)
		require.NoError(t, testapp.FundAccount(chain.BankKeeper, ctx, addr, sdk.NewCoins(sdk.NewInt64Coin("unibi", int64(i+1)))))
	}
	msg, err := json.Marshal(map[string]any{"balances": map[string]any{"addresses": addresses, "denom": "unibi"}})
	require.NoError(t, err)
	expected, err := json.Marshal(amounts)
	require.NoError(t, err)
	return func() ([]byte, error) { return query(ctx.WithGasMeter(sdk.NewInfiniteGasMeter()), msg) }, expected
}

func TestModuleKVContractChunking(t *testing.T) {
	read, want := balanceBatch(t, 4096)
	got, err := read()
	require.NoError(t, err)
	require.Equal(t, want, got)
}

func BenchmarkModuleKVContract(b *testing.B) {
	read, want := balanceBatch(b, 1024)
	got, err := read()
	require.NoError(b, err)
	require.Equal(b, want, got)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		if _, err := read(); err != nil {
			b.Fatal(err)
		}
	}
}
