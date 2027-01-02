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
		"conflicting record": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
					if err := emit([]byte("rome/a"), []byte("1")); err != nil {
						return err
					}
					return emit([]byte("rome/a"), []byte("2"))
				}
			},
			err: "differs from instantiate",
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
		"instantiate fails after upload": {
			edit: func(chain *app.NibiruApp, c *xcontract.Contract[xcontract.None]) {
				c.Fields = []xcontract.Field{{Key: "inflation_account", Value: "nibi1"}}
			},
			err: "instantiate x-rome-test",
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

func reflectContract(chain *app.NibiruApp, name string) xcontract.Contract[xcontract.None] {
	return xcontract.Contract[xcontract.None]{
		Wasm:    &chain.WasmKeeper,
		Role:    "x/rome_" + name,
		Label:   "x-rome-" + name,
		Creator: authtypes.NewModuleAddress("x-rome-" + name),
		Code:    wasmtestdata.ReflectContractWasm,
		Store:   chain.GetKey(mint.StoreKey),
	}
}

func TestActivateAll(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	seedLegacy(chain, ctx)
	a, b, c := reflectContract(chain, "a"), reflectContract(chain, "b"), reflectContract(chain, "c")
	a.Records, a.LegacyPrefixes = legacyRecords(chain), [][]byte{legacyPrefix}

	require.NoError(t, xcontract.ActivateAll(ctx, a, b, c))
	for _, contract := range []xcontract.Contract[xcontract.None]{a, b, c} {
		addr, active := contract.Addr(ctx)
		require.True(t, active, contract.Role)
		require.True(t, chain.WasmKeeper.IsPinnedCode(ctx, chain.WasmKeeper.GetContractInfo(ctx, addr).CodeID))
	}
	addr, _ := a.Addr(ctx)
	require.Equal(t, []byte("1"), chain.WasmKeeper.QueryRaw(ctx, addr, []byte("rome/a")))
	require.Zero(t, legacyCount(chain, ctx))
	require.NoError(t, xcontract.ActivateAll(ctx, a, b, c), "a second activation only validates")
}

func TestActivateAllThirdFails(t *testing.T) {
	for name, edit := range map[string]func(*xcontract.Contract[xcontract.None]){
		"instantiate": func(c *xcontract.Contract[xcontract.None]) {
			c.Fields = []xcontract.Field{{Key: "unknown", Value: "x"}}
		},
		// The first two contracts are staged before the third fails its check.
		"record check": func(c *xcontract.Contract[xcontract.None]) {
			calls := 0
			c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
				calls++
				return emit([]byte("rome/n"), []byte(fmt.Sprint(calls)))
			}
		},
		// Two contracts claiming one role pass their checks; registration fails.
		"registration": func(c *xcontract.Contract[xcontract.None]) { c.Role = "x/rome_a" },
	} {
		t.Run(name, func(t *testing.T) {
			chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
			seedLegacy(chain, ctx)
			a, b, c := reflectContract(chain, "a"), reflectContract(chain, "b"), reflectContract(chain, "c")
			a.Records, a.LegacyPrefixes = legacyRecords(chain), [][]byte{legacyPrefix}
			edit(&c)
			codes := codeCount(chain, ctx)

			require.Error(t, xcontract.ActivateAll(ctx, a, b, c))
			for _, contract := range []xcontract.Contract[xcontract.None]{a, b, c} {
				_, active := contract.Addr(ctx)
				require.False(t, active, contract.Role)
				require.Zero(t, contractCount(chain, ctx, contract.Creator))
			}
			require.Equal(t, codes, codeCount(chain, ctx))
			require.Equal(t, 2, legacyCount(chain, ctx))
		})
	}
}

func TestInstantiateFields(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	k := chain.InflationKeeper
	want := k.GetParams(ctx)
	c := k.Contract()
	snapshot := c.Snapshot
	c.Snapshot = nil
	c.Instantiate = func(ctx sdk.Context) (map[string]any, error) {
		return nil, fmt.Errorf("instantiate fields failed")
	}
	require.ErrorContains(t, c.Activate(ctx), "instantiate fields failed")
	_, active := c.Addr(ctx)
	require.False(t, active)
	require.Zero(t, contractCount(chain, ctx, c.Creator))

	// x-mint takes its state as the top-level field "state".
	c.Instantiate = func(ctx sdk.Context) (map[string]any, error) {
		state, err := snapshot(ctx)
		return map[string]any{"state": state}, err
	}
	require.NoError(t, c.Activate(ctx))
	_, active = c.Addr(ctx)
	require.True(t, active)
	require.Equal(t, want, k.GetParams(ctx))
}

// TestRecordMatchingInstantiate: x-mint's instantiate writes "adapter"; a
// record with the same bytes is accepted, different bytes are refused.
func TestRecordMatchingInstantiate(t *testing.T) {
	chain, ctx := testapp.NewNibiruTestAppAndContextPreXConsensus()
	c := chain.InflationKeeper.Contract()
	adapter := []byte(`"` + c.Creator.String() + `"`)
	c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
		return emit([]byte("adapter"), []byte(`"nibi1other"`))
	}
	require.ErrorContains(t, c.Activate(ctx), "differs from instantiate")
	_, active := c.Addr(ctx)
	require.False(t, active)

	c.Records = func(_ sdk.Context, emit xcontract.Emit) error {
		return emit([]byte("adapter"), adapter)
	}
	require.NoError(t, c.Activate(ctx))
}
