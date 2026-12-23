package app

import (
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	authzkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz/keeper"
	authzmodule "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz/module"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability"
	capabilitykeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/keeper"
	capabilitytypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis"
	crisiskeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/keeper"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	distr "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distrkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"
	feegrantkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant/keeper"
	feegrantmodule "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant/module"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params"
	paramskeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/keeper"
	paramstypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
)

// initSDKKeepers builds the Cosmos SDK keepers that depinject used to
// provide: params, capability, staking, distribution, slashing, evidence,
// crisis, feegrant and authz, plus the genutil module. It mounts their stores
// under the names depinject gave them and registers their modules.
//
// It needs the codecs, the account and bank keepers and the BaseApp, and it
// must run before [NibiruApp.initGovKeeper], which takes the staking keeper.
func (app *NibiruApp) initSDKKeepers(appOpts servertypes.AppOptions) {
	keys := sdk.NewKVStoreKeys(
		paramstypes.StoreKey,
		capabilitytypes.StoreKey,
		stakingtypes.StoreKey,
		distrtypes.StoreKey,
		slashingtypes.StoreKey,
		evidencetypes.StoreKey,
		crisistypes.StoreKey,
		feegrant.StoreKey,
		authzkeeper.StoreKey,
	)
	paramsTKey := storetypes.NewTransientStoreKey(paramstypes.TStoreKey)
	capabilityMemKey := storetypes.NewMemoryStoreKey(capabilitytypes.MemStoreKey)
	for name, key := range keys {
		app.keys[name] = key
		app.mustRegisterStores(key)
	}
	app.tkeys[paramstypes.TStoreKey] = paramsTKey
	app.mustRegisterStores(paramsTKey, capabilityMemKey)

	govAddr := authtypes.NewModuleAddress(govtypes.ModuleName).String()

	app.paramsKeeper = paramskeeper.NewKeeper(
		app.appCodec, app.legacyAmino, keys[paramstypes.StoreKey], paramsTKey)
	initSubspace(app.paramsKeeper)

	app.capabilityKeeper = capabilitykeeper.NewKeeper(
		app.appCodec, keys[capabilitytypes.StoreKey], capabilityMemKey)

	app.StakingKeeper = stakingkeeper.NewKeeper(
		app.appCodec, keys[stakingtypes.StoreKey],
		app.AccountKeeper, app.BankKeeper, govAddr)

	app.DistrKeeper = distrkeeper.NewKeeper(
		app.appCodec, keys[distrtypes.StoreKey],
		app.AccountKeeper, app.BankKeeper, app.StakingKeeper,
		authtypes.FeeCollectorName, govAddr)

	app.slashingKeeper = slashingkeeper.NewKeeper(
		app.appCodec, app.legacyAmino, keys[slashingtypes.StoreKey],
		app.StakingKeeper, govAddr)

	// Distribution must run before slashing: a slash must find the rewards
	// of the validator's current period already withdrawn. This is the
	// alphabetical order depinject used when no hooks order was configured.
	app.StakingKeeper.SetHooks(stakingtypes.NewMultiStakingHooks(
		app.DistrKeeper.Hooks(),
		app.slashingKeeper.Hooks(),
	))

	app.evidenceKeeper = *evidencekeeper.NewKeeper(
		app.appCodec, keys[evidencetypes.StoreKey],
		app.StakingKeeper, app.slashingKeeper)

	var invCheckPeriod uint
	var skipGenesisInvariants bool
	if appOpts != nil {
		invCheckPeriod = cast.ToUint(appOpts.Get(server.FlagInvCheckPeriod))
		skipGenesisInvariants = cast.ToBool(appOpts.Get(crisis.FlagSkipGenesisInvariants))
	}
	app.crisisKeeper = crisiskeeper.NewKeeper(
		app.appCodec, keys[crisistypes.StoreKey], invCheckPeriod,
		app.BankKeeper, authtypes.FeeCollectorName, govAddr)

	app.FeeGrantKeeper = feegrantkeeper.NewKeeper(
		app.appCodec, keys[feegrant.StoreKey], app.AccountKeeper)

	app.authzKeeper = authzkeeper.NewKeeper(
		keys[authzkeeper.StoreKey], app.appCodec, app.MsgServiceRouter(),
		app.AccountKeeper)

	if err := app.RegisterModules(
		params.NewAppModule(app.paramsKeeper),
		capability.NewAppModule(app.appCodec, *app.capabilityKeeper, true),
		staking.NewAppModule(app.appCodec, app.StakingKeeper,
			app.AccountKeeper, app.BankKeeper,
			app.getSubspace(stakingtypes.ModuleName)),
		distr.NewAppModule(app.appCodec, app.DistrKeeper,
			app.AccountKeeper, app.BankKeeper, app.StakingKeeper,
			app.getSubspace(distrtypes.ModuleName)),
		slashing.NewAppModule(app.appCodec, app.slashingKeeper,
			app.AccountKeeper, app.BankKeeper, app.StakingKeeper,
			app.getSubspace(slashingtypes.ModuleName)),
		evidence.NewAppModule(app.evidenceKeeper),
		crisis.NewAppModule(app.crisisKeeper, skipGenesisInvariants,
			app.getSubspace(crisistypes.ModuleName)),
		feegrantmodule.NewAppModule(app.appCodec, app.AccountKeeper,
			app.BankKeeper, app.FeeGrantKeeper, app.interfaceRegistry),
		authzmodule.NewAppModule(app.appCodec, app.authzKeeper,
			app.AccountKeeper, app.BankKeeper, app.interfaceRegistry),
		genutil.NewAppModule(app.AccountKeeper, app.StakingKeeper,
			app.BaseApp.DeliverTx, app.txConfig),
	); err != nil {
		panic(err)
	}
}

func (app *NibiruApp) mustRegisterStores(keys ...storetypes.StoreKey) {
	if err := app.RegisterStores(keys...); err != nil {
		panic(err)
	}
}
