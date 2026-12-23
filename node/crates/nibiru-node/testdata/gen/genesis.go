package main

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasm "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func (out *file) exportWasm(c *testapp.HashChain, contract sdk.AccAddress) {
	ctx, _ := c.Ctx().CacheContext()
	keeper := &c.App.WasmKeeper
	if err := keeper.RegisterXContract(ctx, "x/test", contract); err != nil {
		panic(err)
	}
	if err := keeper.SetXGrant(ctx, "x/test", wasm.XGrant{
		Module: "inflation", Mint: []string{"unibi"}, Burn: []string{"tf/*"},
		SendFromModule: true, Metadata: []string{"tf/*"},
	}); err != nil {
		panic(err)
	}
	out.RoleRecords = map[string]string{}
	it := ctx.KVStore(c.App.GetKey("wasm")).Iterator(nil, nil)
	for ; it.Valid(); it.Next() {
		if key := "wasm/" + b64(it.Key()); out.State[key] != b64(it.Value()) {
			out.RoleRecords[key] = b64(it.Value())
		}
	}
	_ = it.Close()
	genesis := wasmkeeper.ExportGenesis(ctx, keeper)
	for i := range genesis.Codes {
		genesis.Codes[i].CodeBytes = nil
	}
	out.WasmGenesis = string(c.App.AppCodec().MustMarshalJSON(genesis))
}
