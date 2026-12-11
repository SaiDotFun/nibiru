package app

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	paramskeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/keeper"
	ica "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts"
	icacontroller "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/controller"
	icacontrollerkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/controller/keeper"
	icacontrollertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/controller/types"
	icahost "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/host"
	icahostkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/host/keeper"
	icahosttypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/host/types"
	ibctransfer "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer"
	ibctransferkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/keeper"
	ibctransfertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/types"
	ibc "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core"
	ibcclient "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/02-client"
	ibcclientclient "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/02-client/client"
	ibcclienttypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/02-client/types"
	porttypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/05-port/types"
	ibcexported "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/exported"
	ibckeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/keeper"
	ibcwasm "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm"
	ibcwasmkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/keeper"
	ibcwasmtypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/types"
	ibcmock "github.com/NibiruChain/nibiru/v2/lib/ibc-go/testing/mock"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	govclient "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/client"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	govv1beta1types "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
	"github.com/NibiruChain/nibiru/v2/x/wasm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

func initIBCSubspaces(paramsKeeper paramskeeper.Keeper) {
	paramsKeeper.Subspace(ibctransfertypes.ModuleName)
	paramsKeeper.Subspace(ibcexported.ModuleName)
	paramsKeeper.Subspace(icacontrollertypes.SubModuleName)
	paramsKeeper.Subspace(icahosttypes.SubModuleName)
}

// scopeIBCCapabilities runs before the capability keeper is sealed.
func (app *NibiruApp) scopeIBCCapabilities() {
	app.ScopedIBCKeeper = app.capabilityKeeper.ScopeToModule(ibcexported.ModuleName)
	app.ScopedICAControllerKeeper = app.capabilityKeeper.ScopeToModule(icacontrollertypes.SubModuleName)
	app.ScopedICAHostKeeper = app.capabilityKeeper.ScopeToModule(icahosttypes.SubModuleName)
	app.ScopedTransferKeeper = app.capabilityKeeper.ScopeToModule(ibctransfertypes.ModuleName)

	// NOTE: the IBC mock keeper and application module is used only for testing core IBC. Do
	// not replicate if you do not need to test core IBC or light clients.
	_ = app.capabilityKeeper.ScopeToModule(ibcmock.ModuleName)
}

// initIBCKeepers needs the staking and upgrade keepers and runs before x/wasm.
func (app *NibiruApp) initIBCKeepers() {
	app.IbcKeeper = ibckeeper.NewKeeper(
		app.appCodec,
		app.keys[ibcexported.StoreKey],
		app.getSubspace(ibcexported.ModuleName),
		app.StakingKeeper,
		app.UpgradeKeeper,
		app.ScopedIBCKeeper,
	)

	app.ibcTransferKeeper = ibctransferkeeper.NewKeeper(
		app.appCodec,
		app.keys[ibctransfertypes.StoreKey],
		/* paramSubspace */ app.getSubspace(ibctransfertypes.ModuleName),
		/* ibctransfertypes.ICS4Wrapper */ app.IbcKeeper.ChannelKeeper,
		/* ibctransfertypes.ChannelKeeper */ app.IbcKeeper.ChannelKeeper,
		/* ibctransfertypes.PortKeeper */ &app.IbcKeeper.PortKeeper,
		app.AccountKeeper,
		app.BankKeeper,
		app.ScopedTransferKeeper,
	)

	app.icaControllerKeeper = icacontrollerkeeper.NewKeeper(
		app.appCodec, app.keys[icacontrollertypes.StoreKey],
		app.getSubspace(icacontrollertypes.SubModuleName),
		app.IbcKeeper.ChannelKeeper,
		app.IbcKeeper.ChannelKeeper,
		&app.IbcKeeper.PortKeeper,
		app.ScopedICAControllerKeeper,
		app.MsgServiceRouter(),
	)

	app.icaHostKeeper = icahostkeeper.NewKeeper(
		app.appCodec,
		app.keys[icahosttypes.StoreKey],
		app.getSubspace(icahosttypes.SubModuleName),
		app.IbcKeeper.ChannelKeeper,
		app.IbcKeeper.ChannelKeeper,
		&app.IbcKeeper.PortKeeper,
		app.AccountKeeper,
		app.ScopedICAHostKeeper,
		app.MsgServiceRouter(),
	)
	// ICA host needs its query router before module service registration.
	app.icaHostKeeper.WithQueryRouter(app.GRPCQueryRouter())
}

// initIBCWasmClientKeeper shares the VM already installed in x/wasm.
func (app *NibiruApp) initIBCWasmClientKeeper(wasmVM *wasmvm.VM) {
	app.WasmClientKeeper = ibcwasmkeeper.NewKeeperWithVM(
		app.appCodec,
		app.keys[ibcwasmtypes.StoreKey],
		app.IbcKeeper.ClientKeeper,
		authtypes.NewModuleAddress(govtypes.ModuleName).String(),
		wasmVM,
		app.GRPCQueryRouter(),
	)
}

// initIBCRouter runs after x/wasm so its callback route has a keeper.
func (app *NibiruApp) initIBCRouter() {
	ibcRouter := porttypes.NewRouter()

	transferStack := ibctransfer.NewIBCModule(app.ibcTransferKeeper)

	// Create Interchain Accounts Stack
	// SendPacket, since it is originating from the application to core IBC:
	// icaAuthModuleKeeper.SendTx -> icaController.SendPacket -> channel.SendPacket
	var icaControllerStack porttypes.IBCModule
	// integration point for custom authentication modules
	// see https://medium.com/the-interchain-foundation/ibc-go-v6-changes-to-interchain-accounts-and-how-it-impacts-your-chain-806c185300d7
	var noAuthzModule porttypes.IBCModule
	icaControllerStack = icacontroller.NewIBCMiddleware(noAuthzModule, app.icaControllerKeeper)

	icaHostStack := icahost.NewIBCModule(app.icaHostKeeper)

	wasmStack := wasm.NewIBCHandler(
		app.WasmKeeper,
		app.IbcKeeper.ChannelKeeper,
		app.IbcKeeper.ChannelKeeper,
	)

	// Add transfer stack to IBC Router
	ibcRouter.
		AddRoute(icahosttypes.SubModuleName, icaHostStack).
		AddRoute(icacontrollertypes.SubModuleName, icaControllerStack).
		AddRoute(ibctransfertypes.ModuleName, transferStack).
		AddRoute(wasmtypes.ModuleName, wasmStack)

	/* SetRouter finalizes all routes by sealing the router.
	   No more routes can be added. */
	app.IbcKeeper.SetRouter(ibcRouter)
}

func (app *NibiruApp) registerIBCLegacyProposalRoute(router govv1beta1types.Router) {
	router.AddRoute(ibcclienttypes.RouterKey, ibcclient.NewClientProposalHandler(app.IbcKeeper.ClientKeeper))
}

func newGovModuleBasicWithIBC(handlers ...govclient.ProposalHandler) GovModule {
	return NewGovModuleBasic(append(handlers, ibcclientclient.UpdateClientProposalHandler, ibcclientclient.UpgradeProposalHandler)...)
}

func (app *NibiruApp) ibcModules() []module.AppModule {
	return []module.AppModule{
		ibc.NewAppModule(app.IbcKeeper),
		ibctransfer.NewAppModule(app.ibcTransferKeeper),
		ica.NewAppModule(&app.icaControllerKeeper, &app.icaHostKeeper),
		ibcwasm.NewAppModule(app.WasmClientKeeper),
	}
}
