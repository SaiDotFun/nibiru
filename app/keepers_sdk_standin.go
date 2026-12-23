package app

// Stand-in until lane s2 lands app/keepers_sdk.go: the Cosmos SDK keepers
// that depinject used to build, constructed the same way its providers did.

import (
	"github.com/spf13/cast"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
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

func (app *NibiruApp) initSDKKeepers(appOpts servertypes.AppOptions) {
	cdc := app.appCodec
	govModuleAddr := authtypes.NewModuleAddress(govtypes.ModuleName).String()

	app.paramsKeeper = paramskeeper.NewKeeper(cdc, app.legacyAmino,
		app.keys[paramstypes.StoreKey], app.tkeys[paramsTransientKey])
	app.capabilityKeeper = capabilitykeeper.NewKeeper(cdc,
		app.keys[capabilitytypes.StoreKey], app.memKeys[capabilityMemKey])
	app.StakingKeeper = stakingkeeper.NewKeeper(cdc,
		app.keys[stakingtypes.StoreKey], app.AccountKeeper, app.BankKeeper,
		govModuleAddr)
	app.DistrKeeper = distrkeeper.NewKeeper(cdc, app.keys[distrtypes.StoreKey],
		app.AccountKeeper, app.BankKeeper, app.StakingKeeper,
		authtypes.FeeCollectorName, govModuleAddr)
	app.slashingKeeper = slashingkeeper.NewKeeper(cdc, app.legacyAmino,
		app.keys[slashingtypes.StoreKey], app.StakingKeeper, govModuleAddr)
	// depinject ordered staking hooks by module name.
	app.StakingKeeper.SetHooks(stakingtypes.NewMultiStakingHooks(
		app.DistrKeeper.Hooks(), app.slashingKeeper.Hooks()))
	app.crisisKeeper = crisiskeeper.NewKeeper(cdc, app.keys[crisistypes.StoreKey],
		cast.ToUint(appOpts.Get(server.FlagInvCheckPeriod)), app.BankKeeper,
		authtypes.FeeCollectorName, govModuleAddr)
	app.authzKeeper = authzkeeper.NewKeeper(app.keys[authzkeeper.StoreKey], cdc,
		app.MsgServiceRouter(), app.AccountKeeper)
	app.FeeGrantKeeper = feegrantkeeper.NewKeeper(cdc, app.keys[feegrant.StoreKey],
		app.AccountKeeper)
	app.evidenceKeeper = *evidencekeeper.NewKeeper(cdc,
		app.keys[evidencetypes.StoreKey], app.StakingKeeper, app.slashingKeeper)
}

func (app *NibiruApp) sdkModules(appOpts servertypes.AppOptions) []module.AppModule {
	cdc := app.appCodec
	return []module.AppModule{
		capability.NewAppModule(cdc, *app.capabilityKeeper, true),
		staking.NewAppModule(cdc, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, nil),
		distr.NewAppModule(cdc, app.DistrKeeper, app.AccountKeeper, app.BankKeeper, app.StakingKeeper, nil),
		slashing.NewAppModule(cdc, app.slashingKeeper, app.AccountKeeper, app.BankKeeper, app.StakingKeeper, nil),
		crisis.NewAppModule(app.crisisKeeper,
			cast.ToBool(appOpts.Get(crisis.FlagSkipGenesisInvariants)), nil),
		authzmodule.NewAppModule(cdc, app.authzKeeper, app.AccountKeeper, app.BankKeeper, app.interfaceRegistry),
		feegrantmodule.NewAppModule(cdc, app.AccountKeeper, app.BankKeeper, app.FeeGrantKeeper, app.interfaceRegistry),
		evidence.NewAppModule(app.evidenceKeeper),
		genutil.NewAppModule(app.AccountKeeper, app.StakingKeeper, app.DeliverTx, app.txConfig),
		params.NewAppModule(app.paramsKeeper),
	}
}
