package xcontract_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmtestdata "github.com/NibiruChain/nibiru/v2/x/wasm/testdata"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract"
)

// legacyPrefix holds test records in the mint store, outside its namespaces.
var legacyPrefix = []byte{0x7f}

func seedLegacy(chain *app.NibiruApp, ctx sdk.Context) {
	store := ctx.KVStore(chain.GetKey(mint.StoreKey))
	store.Set(append(legacyPrefix, 'a'), []byte("1"))
	store.Set(append(legacyPrefix, 'b'), []byte("2"))
}

// legacyRecords converts the legacy test records to the contract layout.
func legacyRecords(chain *app.NibiruApp) func(sdk.Context, xcontract.Emit) error {
	return func(ctx sdk.Context, emit xcontract.Emit) error {
		store := ctx.KVStore(chain.GetKey(mint.StoreKey))
		iter := store.Iterator(legacyPrefix, []byte{0x80})
		defer iter.Close()
		for ; iter.Valid(); iter.Next() {
			key := append([]byte("rome/"), iter.Key()[1:]...)
			if err := emit(key, iter.Value()); err != nil {
				return err
			}
		}
		return nil
	}
}

func legacyCount(chain *app.NibiruApp, ctx sdk.Context) int {
	store := ctx.KVStore(chain.GetKey(mint.StoreKey))
	iter := store.Iterator(legacyPrefix, []byte{0x80})
	defer iter.Close()
	n := 0
	for ; iter.Valid(); iter.Next() {
		n++
	}
	return n
}

func codeCount(chain *app.NibiruApp, ctx sdk.Context) int {
	n := 0
	chain.WasmKeeper.IterateCodeInfos(ctx, func(uint64, wasmtypes.CodeInfo) bool { n++; return false })
	return n
}

func contractCount(chain *app.NibiruApp, ctx sdk.Context, creator sdk.AccAddress) int {
	n := 0
	chain.WasmKeeper.IterateContractsByCreator(ctx, creator, func(sdk.AccAddress) bool { n++; return false })
	return n
}

func TestSnapshotAndRecords(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	seedLegacy(chain, ctx)
	want := chain.InflationKeeper.GetParams(ctx)
	c := chain.InflationKeeper.Contract()
	c.Records = legacyRecords(chain)
	c.LegacyPrefixes = [][]byte{legacyPrefix}

	require.NoError(t, c.Activate(ctx))
	addr, active := c.Addr(ctx)
	require.True(t, active)
	require.Equal(t, []byte("1"), chain.WasmKeeper.QueryRaw(ctx, addr, []byte("rome/a")))
	require.Equal(t, []byte("2"), chain.WasmKeeper.QueryRaw(ctx, addr, []byte("rome/b")))
	require.Zero(t, legacyCount(chain, ctx))
	require.True(t, chain.WasmKeeper.IsPinnedCode(ctx, chain.WasmKeeper.GetContractInfo(ctx, addr).CodeID))
	_, err := chain.InflationKeeper.Params.Get(ctx)
	require.Error(t, err, "legacy params stay deleted")
	require.Equal(t, want, chain.InflationKeeper.GetParams(ctx))

	// After genesis, the module writes its legacy state again and Init checks
	// the records the Wasm genesis restored, without writing them.
	seedLegacy(chain, ctx)
	chain.InflationKeeper.Params.Set(ctx, want)
	require.NoError(t, c.Init(ctx, false))
	require.Zero(t, legacyCount(chain, ctx))

	seedLegacy(chain, ctx)
	chain.InflationKeeper.Params.Set(ctx, want)
	ctx.KVStore(chain.GetKey(mint.StoreKey)).Set(append(legacyPrefix, 'b'), []byte("3"))
	require.ErrorContains(t, c.Init(ctx, false), `record 726f6d652f62 differs from legacy state`)
	require.Equal(t, 2, legacyCount(chain, ctx))
}

func TestRecordsOnly(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	seedLegacy(chain, ctx)
	c := xcontract.Contract[xcontract.None]{
		Wasm:           &chain.WasmKeeper,
		Role:           "x/rome_test",
		Label:          "x-rome-test",
		Creator:        authtypes.NewModuleAddress("x-rome-test"),
		Code:           wasmtestdata.ReflectContractWasm,
		Store:          chain.GetKey(mint.StoreKey),
		LegacyPrefixes: [][]byte{legacyPrefix},
		Records:        legacyRecords(chain),
	}
	require.NoError(t, c.Activate(ctx))
	addr, active := c.Addr(ctx)
	require.True(t, active)
	require.Equal(t, []byte("2"), chain.WasmKeeper.QueryRaw(ctx, addr, []byte("rome/b")))
	require.Zero(t, legacyCount(chain, ctx))
	require.NoError(t, c.Activate(ctx), "a second activation only validates")
}

func TestFailureLeavesNoState(t *testing.T) {
	calls := 0
	for name, tc := range map[string]struct {
		edit func(*app.NibiruApp, *xcontract.Contract[xcontract.None])
		err  string
	}{
		"record collides with instantiate state": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				// Reflect stores its config under "config" at instantiation.
				c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
					return emit([]byte("config"), []byte("{}"))
				}
			},
			err: "duplicate key",
		},
		"records differ between runs": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
					calls++
					return emit([]byte("rome/n"), []byte(fmt.Sprint(calls)))
				}
			},
			err: "check x-rome-test records",
		},
		"field missing from contract": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				c.Fields = []xcontract.Field{{Key: "inflation_account", Value: "nibi1"}}
			},
			err: "read x-rome-test inflation account",
		},
		"invalid role": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) { c.Role = "x/Bad" },
			err:  "invalid X contract role",
		},
		"snapshot fails": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				c.Snapshot = func(sdk.Context) (xcontract.None, error) {
					return xcontract.None{}, fmt.Errorf("snapshot failed")
				}
			},
			err: "snapshot failed",
		},
	} {
		t.Run(name, func(t *testing.T) {
			chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
			seedLegacy(chain, ctx)
			creator := authtypes.NewModuleAddress("x-rome-test")
			c := xcontract.Contract[xcontract.None]{
				Wasm:           &chain.WasmKeeper,
				Role:           "x/rome_test",
				Label:          "x-rome-test",
				Creator:        creator,
				Code:           wasmtestdata.ReflectContractWasm,
				Store:          chain.GetKey(mint.StoreKey),
				LegacyPrefixes: [][]byte{legacyPrefix},
				Records:        legacyRecords(chain),
			}
			tc.edit(chain, &c)
			codes := codeCount(chain, ctx)

			require.ErrorContains(t, c.Activate(ctx), tc.err)
			_, active := c.Addr(ctx)
			require.False(t, active)
			require.Zero(t, contractCount(chain, ctx, creator))
			require.Equal(t, codes, codeCount(chain, ctx))
			require.Equal(t, 2, legacyCount(chain, ctx))
		})
	}
}
