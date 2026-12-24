// Package legacytest supplies the retired devgas store to historical tests.
package legacytest

import (
	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/mem"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	devgas "github.com/NibiruChain/nibiru/v2/x/devgas/v1"
	"github.com/NibiruChain/nibiru/v2/x/devgas/v1/keeper"
	"github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
)

type App struct {
	*app.NibiruApp
	DevGasKeeper keeper.Keeper
	DevGasKey    *storetypes.KVStoreKey
}

// Attach keeps devgas writes in memory, outside the live application's stores.
// Use the returned context for direct keeper calls only. It does not persist across commits.
func Attach(a *app.NibiruApp, ctx sdk.Context) (*App, sdk.Context) {
	key := storetypes.NewKVStoreKey(types.StoreKey)
	ctx = ctx.WithMultiStore(legacyStore{ctx.MultiStore(), key, mem.NewStore()})
	k := keeper.NewKeeper(key, a.AppCodec(), a.BankKeeper, a.WasmKeeper, a.AccountKeeper,
		authtypes.FeeCollectorName, authtypes.NewModuleAddress(govtypes.ModuleName).String())
	devgas.InitGenesis(ctx, k, *types.DefaultGenesisState())
	return &App{a, k, key}, ctx
}

type legacyStore struct {
	sdk.MultiStore
	key   *storetypes.KVStoreKey
	store sdk.KVStore
}

func (s legacyStore) GetKVStore(key storetypes.StoreKey) sdk.KVStore {
	if key == s.key {
		return s.store
	}
	return s.MultiStore.GetKVStore(key)
}
