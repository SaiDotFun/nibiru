package app

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	autocliv1 "cosmossdk.io/api/cosmos/autocli/v1"
	reflectionv1 "cosmossdk.io/api/cosmos/reflection/v1"
	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/gorilla/mux"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/rakyll/statik/fs"
	"github.com/spf13/cast"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/grpc/node"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/grpc/tmservice"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/runtime"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/runtime/services"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/api"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/std"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/streaming"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/testdata"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/version"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth"
	authante "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/ante"
	authkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/keeper"
	authsims "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/simulation"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	authzkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz/keeper"
	authzmodule "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/authz/module"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability"
	capabilitykeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/keeper"
	capabilitytypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	distr "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant"
	feegrantmodule "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/feegrant/module"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil"
	genutiltypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params"
	paramsclient "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/client"
	paramstypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/bank"
	consensustypes "github.com/NibiruChain/nibiru/v2/x/consensus/types"
	"github.com/NibiruChain/nibiru/v2/x/upgrade"
	upgradeclient "github.com/NibiruChain/nibiru/v2/x/upgrade/client"

	ica "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts"
	icacontrollertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/controller/types"
	icahosttypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/host/types"
	icatypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/27-interchain-accounts/types"
	ibctransfer "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer"
	ibctransferkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/keeper"
	ibctransfertypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/apps/transfer/types"
	ibc "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core"
	ibcclientclient "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/02-client/client"
	ibcexported "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/exported"
	ibckeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/keeper"
	ibctm "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/07-tendermint"
	ibcwasm "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm"
	ibcwasmkeeper "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/keeper"
	ibcwasmtypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/types"
	ibctesting "github.com/NibiruChain/nibiru/v2/lib/ibc-go/testing"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"

	"github.com/NibiruChain/nibiru/v2/x/wasm"
	wasmkeeper "github.com/NibiruChain/nibiru/v2/x/wasm/keeper"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"

	"github.com/NibiruChain/nibiru/v2/app/ante"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/app/wasmext"
	"github.com/NibiruChain/nibiru/v2/eth"
	cryptocodec "github.com/NibiruChain/nibiru/v2/eth/crypto/codec"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmante"
	"github.com/NibiruChain/nibiru/v2/evm/evmmodule"
	bankkeeper "github.com/NibiruChain/nibiru/v2/x/bank/keeper"
	consensusmodule "github.com/NibiruChain/nibiru/v2/x/consensus"
	consensuskeeper "github.com/NibiruChain/nibiru/v2/x/consensus/keeper"
	"github.com/NibiruChain/nibiru/v2/x/devgas/v1"
	devgastypes "github.com/NibiruChain/nibiru/v2/x/devgas/v1/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/epochs/epochsmod"
	"github.com/NibiruChain/nibiru/v2/x/genmsg"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	"github.com/NibiruChain/nibiru/v2/x/mint/mintmod"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
	"github.com/NibiruChain/nibiru/v2/x/oracle/oraclemod"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	sudokeeper "github.com/NibiruChain/nibiru/v2/x/sudo/keeper"
	"github.com/NibiruChain/nibiru/v2/x/sudo/sudomodule"
	tokenfactory "github.com/NibiruChain/nibiru/v2/x/tokenfactory"
	tokenfactorytypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"

	// force call init() of the geth tracers
	_ "github.com/ethereum/go-ethereum/eth/tracers/native"
)

const (
	appName                  = "Nibiru"
	DisplayDenom             = "NIBI"
	deprecatedIBCFeeStoreKey = "feeibc"
)

var (
	// DefaultNodeHome default home directories for the application daemon
	DefaultNodeHome string

	// ModuleBasics defines the module BasicManager is in charge of setting up basic,
	// non-dependant module elements, such as codec registration
	// and genesis verification.
	ModuleBasics = module.NewBasicManager(
		AuthModule{},
		genutil.NewAppModuleBasic(genutiltypes.DefaultMessageValidator),
		BankModule{},
		capability.AppModuleBasic{},
		StakingModule{},
		distr.AppModuleBasic{},
		NewGovModuleBasic(
			paramsclient.ProposalHandler,
			upgradeclient.LegacyProposalHandler,
			upgradeclient.LegacyCancelProposalHandler,
			ibcclientclient.UpdateClientProposalHandler,
			ibcclientclient.UpgradeProposalHandler,
		),
		params.AppModuleBasic{},
		CrisisModule{},
		slashing.AppModuleBasic{},
		feegrantmodule.AppModuleBasic{},
		upgrade.AppModuleBasic{},
		evidence.AppModuleBasic{},
		authzmodule.AppModuleBasic{},
		// ibc 'AppModuleBasic's
		ibc.AppModuleBasic{},
		ibctransfer.AppModuleBasic{},
		ibctm.AppModuleBasic{},
		ica.AppModuleBasic{},
		ibcwasm.AppModuleBasic{},
		// native x/
		evmmodule.AppModuleBasic{},
		oraclemod.AppModuleBasic{},
		epochsmod.AppModuleBasic{},
		mintmod.AppModuleBasic{},
		sudomodule.AppModuleBasic{},
		wasm.AppModuleBasic{},
		devgas.AppModuleBasic{},
		tokenfactory.AppModuleBasic{},
		genmsg.AppModule{},
	)

	// module account permissions
	maccPerms = map[string][]string{
		authtypes.FeeCollectorName:     nil,
		distrtypes.ModuleName:          nil,
		mint.ModuleName:                {authtypes.Minter, authtypes.Burner},
		stakingtypes.BondedPoolName:    {authtypes.Burner, authtypes.Staking},
		stakingtypes.NotBondedPoolName: {authtypes.Burner, authtypes.Staking},
		govtypes.ModuleName:            {authtypes.Burner},
		oracletypes.ModuleName:         {},
		ibctransfertypes.ModuleName:    {authtypes.Minter, authtypes.Burner},
		icatypes.ModuleName:            {},

		evm.ModuleName:                  {authtypes.Minter, authtypes.Burner},
		epochs.ModuleName:               {},
		sudo.ModuleName:                 {},
		nutil.TreasuryPoolModuleAccount: {},
		wasmtypes.ModuleName:            {authtypes.Burner},
		tokenfactorytypes.ModuleName:    {authtypes.Minter, authtypes.Burner},
	}
)

var (
	_ runtime.AppI            = (*NibiruApp)(nil)
	_ servertypes.Application = (*NibiruApp)(nil)
	_ ibctesting.TestingApp   = (*NibiruApp)(nil)
)

// NibiruApp extends an ABCI application, but with most of its parameters
// exported. They are exported for convenience in creating helper functions, as
// object capabilities aren't needed for testing.
type NibiruApp struct {
	*baseapp.BaseApp

	ModuleManager *module.Manager
	configurator  module.Configurator

	legacyAmino       *codec.LegacyAmino
	appCodec          codec.Codec
	txConfig          client.TxConfig
	interfaceRegistry codectypes.InterfaceRegistry
	EvmMempool        *evm.Mempool
	wasmVM            *wasmvm.VM
	newWasmVM         func(string) (*wasmvm.VM, error)

	// keys to access the substores
	keys    map[string]*storetypes.KVStoreKey
	tkeys   map[string]*storetypes.TransientStoreKey
	memKeys map[string]*storetypes.MemoryStoreKey

	AppKeepers // embed all module keepers

	// simulation manager
	sm *module.SimulationManager
}

func init() {
	SetPrefixes(appconst.AccountAddressPrefix)
	sdk.DefaultBondDenom = appconst.DENOM_UNIBI

	userHomeDir, err := os.UserHomeDir()
	if err != nil {
		panic(err)
	}

	DefaultNodeHome = filepath.Join(userHomeDir, ".nibid")

	// Override Wasm size limitation from WASMD.
	//   - allow for larger wasm files
	wasmtypes.MaxWasmSize = 3 * 1024 * 1024 // 3MB
	wasmtypes.MaxProposalWasmSize = wasmtypes.MaxWasmSize
}

// GetWasmOpts build wasm options
func GetWasmOpts(
	nibiru NibiruApp,
	appOpts servertypes.AppOptions,
	wasmMsgHandlerArgs wasmext.MsgHandlerArgs,
) []wasmkeeper.Option {
	var wasmOpts []wasmkeeper.Option
	if cast.ToBool(appOpts.Get("telemetry.enabled")) {
		wasmOpts = append(wasmOpts, wasmkeeper.WithVMCacheMetrics(prometheus.DefaultRegisterer))
	}

	return append(wasmOpts, wasmext.NibiruWasmOptions(
		nibiru.GRPCQueryRouter(),
		nibiru.appCodec,
		wasmMsgHandlerArgs,
	)...)
}

const DefaultMaxTxGasWanted uint64 = 0

// NewNibiruApp returns a reference to an initialized NibiruApp.
func NewNibiruApp(
	logger log.Logger,
	db dbm.DB,
	traceStore io.Writer,
	loadLatest bool,
	appOpts servertypes.AppOptions,
	baseAppOptions ...func(*baseapp.BaseApp),
) *NibiruApp {
	evmMempool := evm.NewMempool(evmante.MaxPendingTxsPerSender)
	baseAppOptions = append(baseAppOptions, baseapp.SetMempool(evmMempool))

	app := &NibiruApp{
		EvmMempool: evmMempool,
		keys: sdk.NewKVStoreKeys(
			// Cosmos SDK modules. Auth's store is named "acc".
			authtypes.StoreKey,
			banktypes.StoreKey,
			stakingtypes.StoreKey,
			distrtypes.StoreKey,
			slashingtypes.StoreKey,
			crisistypes.StoreKey,
			capabilitytypes.StoreKey,
			paramstypes.StoreKey,
			authzkeeper.StoreKey,
			feegrant.StoreKey,
			evidencetypes.StoreKey,
			govtypes.StoreKey,
			upgradetypes.StoreKey,

			// ibc keys
			ibctransfertypes.StoreKey,
			// Retain the empty historical ICS-29 store as an inert tombstone.
			deprecatedIBCFeeStoreKey,
			ibcexported.StoreKey,
			icahosttypes.StoreKey,
			icacontrollertypes.StoreKey,
			ibcwasmtypes.StoreKey,

			// nibiru x/ keys
			//
			// consensustypes.StoreKey ("consensus") is the store the Cosmos SDK
			// x/consensus module mounted through depinject. It must be mounted
			// exactly once and keep its name: unmounted, it drops out of the
			// commit info and changes the app hash; mounted twice, the store
			// panics at load.
			consensustypes.StoreKey,
			epochs.StoreKey,
			oracletypes.StoreKey,
			mint.StoreKey,
			sudo.StoreKey,
			evm.StoreKey,
			wasmtypes.StoreKey,
			devgastypes.StoreKey,
			tokenfactorytypes.StoreKey,
		),
		tkeys: sdk.NewTransientStoreKeys(
			bankTransientKey,
			paramsTransientKey,
			evm.TransientKey,
		),
		memKeys: sdk.NewMemoryStoreKeys(capabilityMemKey),
	}
	interfaceRegistry := codectypes.NewInterfaceRegistry()
	app.interfaceRegistry = interfaceRegistry
	app.legacyAmino = codec.NewLegacyAmino()
	std.RegisterInterfaces(interfaceRegistry)
	std.RegisterLegacyAminoCodec(app.legacyAmino)
	protoCodec := codec.NewProtoCodec(interfaceRegistry)
	app.appCodec = protoCodec
	app.txConfig = authtx.NewTxConfig(protoCodec, authtx.DefaultSignModes)

	bApp := baseapp.NewBaseApp(appName, logger, db, app.txConfig.TxDecoder(), baseAppOptions...)
	bApp.SetCommitMultiStoreTracer(traceStore)
	bApp.SetVersion(version.Version)
	bApp.SetInterfaceRegistry(interfaceRegistry)
	bApp.SetTxEncoder(app.txConfig.TxEncoder())
	app.BaseApp = bApp
	app.configurator = module.NewConfigurator(app.appCodec, app.MsgServiceRouter(), app.GRPCQueryRouter())
	app.MountKVStores(app.keys)
	app.MountTransientStores(app.tkeys)
	app.MountMemoryStores(app.memKeys)

	app.SudoKeeper = sudokeeper.NewKeeper(app.appCodec, app.keys[sudo.StoreKey])
	app.initAuthBankKeepers()
	app.initSDKKeepers(appOpts)

	// Construct these keepers before IBC and Wasm, which depend on them.
	app.initGovKeeper()
	app.initUpgradeKeeper(appOpts)
	wasmConfig := app.initNonDepinjectKeepers(appOpts)
	app.ConsensusKeeper = consensuskeeper.NewKeeper(
		app.appCodec, app.keys[consensustypes.StoreKey], &app.WasmKeeper,
		app.SudoKeeper)
	// The x/consensus Keeper is baseapp's param store: InitChain stores the
	// genesis consensus params through it, and BeginBlock, every tx and
	// EndBlock read them. depinject used to set this through the Cosmos SDK
	// module's BaseAppOption. It must be set before app.Load seals the app.
	app.SetParamStore(app.ConsensusKeeper)
	app.SetCommitWaitSource(app.ConsensusKeeper.CommitWait, app.warmXConsensusCommitWait)

	modules := append(app.sdkModules(appOpts),
		auth.NewAppModule(app.appCodec, app.AccountKeeper, authsims.RandomGenesisAccounts, nil),
		bank.NewAppModule(app.appCodec, app.BankKeeper, app.AccountKeeper, nil),
		gov.NewAppModule(app.appCodec, app.GovKeeper, app.AccountKeeper, app.BankKeeper, app.getSubspace(govtypes.ModuleName)),
		upgrade.NewAppModule(app.UpgradeKeeper),

		// Nibiru modules
		epochsmod.NewAppModule(app.appCodec, app.EpochsKeeper),
		oraclemod.NewAppModule(app.appCodec, app.OracleKeeper),
		mintmod.NewAppModule(app.InflationKeeper, app.AccountKeeper),
		sudomodule.NewAppModule(app.appCodec, app.SudoKeeper),
		evmmodule.NewAppModule(app.EvmKeeper, app.AccountKeeper),
		genmsg.NewAppModule(app.MsgServiceRouter()),

		// ibc
		ibc.NewAppModule(app.IbcKeeper),
		ibctransfer.NewAppModule(app.ibcTransferKeeper),
		ica.NewAppModule(&app.icaControllerKeeper, &app.icaHostKeeper),
		ibcwasm.NewAppModule(app.WasmClientKeeper),

		// wasm
		wasm.NewAppModule(app.appCodec, &app.WasmKeeper, app.StakingKeeper, app.AccountKeeper, app.BankKeeper, app.MsgServiceRouter(), app.getSubspace(wasmtypes.ModuleName)),
		devgas.NewAppModule(app.DevGasKeeper, app.AccountKeeper),
		tokenfactory.NewAppModule(app.TokenFactoryKeeper, app.AccountKeeper),
		consensusmodule.NewAppModule(app.ConsensusKeeper),
	)
	app.ModuleManager = module.NewManager(modules...)
	app.ModuleManager.SetOrderBeginBlockers(orderedModuleNames...)
	app.ModuleManager.SetOrderEndBlockers(orderedModuleNames...)
	app.ModuleManager.SetOrderInitGenesis(orderedModuleNames...)
	app.ModuleManager.SetOrderExportGenesis(orderedModuleNames...)
	for _, m := range modules {
		m.RegisterInterfaces(interfaceRegistry)
		m.RegisterLegacyAminoCodec(app.legacyAmino)
	}
	app.ModuleManager.RegisterServices(app.configurator)

	// make sure to get the ibc tendermint client interface types
	ibctm.AppModuleBasic{}.RegisterInterfaces(app.interfaceRegistry)
	ibctm.AppModuleBasic{}.RegisterLegacyAminoCodec(app.legacyAmino)

	// make sure to register the eth crypto codec types
	cryptocodec.RegisterInterfaces(app.interfaceRegistry)
	cryptocodec.RegisterCrypto(app.legacyAmino)

	// Register the custom EthAccount interface so auth genesis accounts can be
	// decoded and persisted by the account keeper.
	eth.RegisterInterfaces(app.interfaceRegistry)

	// load state streaming if enabled
	if _, _, err := streaming.LoadStreamingServices(app.BaseApp, appOpts, app.appCodec, logger, app.kvStoreKeys()); err != nil {
		logger.Error("failed to load state streaming", "err", err)
		os.Exit(1)
	}

	/****  Module Options ****/

	app.ModuleManager.RegisterInvariants(app.crisisKeeper)

	app.setupUpgrades()

	// add test gRPC service for testing gRPC queries in isolation
	testdata.RegisterQueryServer(app.GRPCQueryRouter(), testdata.QueryImpl{})

	// create the simulation manager and define the order of the modules for deterministic simulations
	//
	// NOTE: this is not required apps that don't use the simulator for fuzz testing
	// transactions
	overrideModules := map[string]module.AppModuleSimulation{
		authtypes.ModuleName: auth.NewAppModule(app.appCodec, app.AccountKeeper, authsims.RandomGenesisAccounts, app.getSubspace(authtypes.ModuleName)),
	}
	app.sm = module.NewSimulationManagerFromAppModules(app.ModuleManager.Modules, overrideModules)

	app.sm.RegisterStoreDecoders()

	// InitChainer seeds the complete version map before InitGenesis.
	app.SetInitChainer(app.InitChainer)

	// initialize custom antehandler
	app.SetAnteHandler(NewAnteHandler(app.AppKeepers, ante.AnteHandlerOptions{
		HandlerOptions: authante.HandlerOptions{
			AccountKeeper:          app.AccountKeeper,
			BankKeeper:             app.BankKeeper,
			FeegrantKeeper:         app.FeeGrantKeeper,
			SignModeHandler:        app.txConfig.SignModeHandler(),
			SigGasConsumer:         authante.DefaultSigVerificationGasConsumer,
			ExtensionOptionChecker: func(*codectypes.Any) bool { return true },
		},
		IBCKeeper:         app.IbcKeeper,
		TxCounterStoreKey: app.keys[wasmtypes.StoreKey],
		WasmConfig:        &wasmConfig,
		// TODO: feat(evm): enable app/server/config flag for Evm MaxTxGasWanted.
		MaxTxGasWanted: DefaultMaxTxGasWanted,
		EvmKeeper:      app.EvmKeeper,
		EvmMempool:     app.EvmMempool,
		AccountKeeper:  app.AccountKeeper,
	}))
	app.SetPrepareProposal(NewEVMPrepareProposalHandler(app, app.BaseApp))
	app.SetProcessProposal(
		baseapp.NewDefaultProposalHandler(app.EvmMempool, app.BaseApp).
			ProcessProposalHandler(),
	)

	// register snapshot extensions
	if snapshotManager := app.SnapshotManager(); snapshotManager != nil {
		if err := snapshotManager.RegisterExtensions(
			wasmkeeper.NewWasmSnapshotter(
				app.CommitMultiStore(),
				&app.WasmKeeper,
			),
			ibcwasmkeeper.NewWasmSnapshotter(
				app.CommitMultiStore(),
				&app.WasmClientKeeper,
			),
		); err != nil {
			panic("failed to add wasm snapshot extension.")
		}
	}

	if err := app.registerRuntimeServices(); err != nil {
		panic(err)
	}
	app.SetBeginBlocker(app.BeginBlocker)
	app.SetEndBlocker(app.EndBlocker)
	if loadLatest {
		if err := app.LoadLatestVersion(); err != nil {
			panic(err)
		}
	}

	if loadLatest {
		app.warmXConsensusCommitWait()
		app.RefreshCommittedCommitWait()
		if app.LastBlockHeight() > 0 {
			app.UpgradeKeeper.WarmProtocolVersion(app.NewUncachedContext(true, cmtproto.Header{Height: app.LastBlockHeight(), Time: time.Unix(1, 0).UTC()}))
		}
	}

	return app
}

// Name returns the name of the App
func (app *NibiruApp) Name() string { return app.BaseApp.Name() }

// BeginBlocker application updates every begin block
func (app *NibiruApp) BeginBlocker(ctx sdk.Context, req sdk.RequestBeginBlock) sdk.ResponseBeginBlock {
	return app.ModuleManager.BeginBlock(ctx, req)
}

// EndBlocker application updates every end block
func (app *NibiruApp) EndBlocker(ctx sdk.Context, req sdk.RequestEndBlock) sdk.ResponseEndBlock {
	return app.ModuleManager.EndBlock(ctx, req)
}

// InitChainer application update at chain initialization
func (app *NibiruApp) InitChainer(ctx sdk.Context, req abci.RequestInitChain) abci.ResponseInitChain {
	var genesisState GenesisState
	if err := json.Unmarshal(req.AppStateBytes, &genesisState); err != nil {
		panic(err)
	}
	EnsureERC2470AuthAccount(app.appCodec, genesisState)
	res := app.ModuleManager.InitGenesis(ctx, app.appCodec, genesisState)
	if req.ConsensusParams == nil {
		// Like x-consensus, keep the legacy test harness with no consensus params
		// free of chain contracts. Real chain genesis supplies consensus params.
		app.UpgradeKeeper.SetModuleVersionMap(ctx, app.ModuleManager.GetVersionMap())
	} else if err := app.UpgradeKeeper.InitContract(ctx, app.ModuleManager.GetVersionMap()); err != nil {
		panic(fmt.Errorf("initialize x-upgrade contract: %w", err))
	}

	// Restore registered mint contracts. Only the x-mint-wasm upgrade creates one.
	if err := app.InflationKeeper.InitContract(ctx, false); err != nil {
		panic(fmt.Errorf("initialize x-mint contract: %w", err))
	}

	// Create x-consensus after module genesis: it is seeded from the params
	// baseapp stored before genesis, Wasm genesis must have run, and on an
	// imported genesis the contract already exists, so this is a no-op. It is
	// not a module InitGenesis because Manager.InitGenesis skips modules that
	// are missing from the genesis JSON. A chain without the contract would
	// silently keep static params, so fail loudly instead. The one exception
	// is a genesis without consensus params, which only test harnesses send.
	err := app.ConsensusKeeper.EnsureXConsensus(ctx)
	switch {
	case errors.Is(err, consensuskeeper.ErrNoStoredParams):
		ctx.Logger().Info("x-consensus not created: genesis has no consensus params",
			"module", consensustypes.ModuleName)
	case err != nil:
		panic(fmt.Errorf("create x-consensus at genesis: %w", err))
	default:
		// An imported genesis can carry a set commit wait. Load it so the
		// first height already uses it.
		if err := app.ConsensusKeeper.WarmCommitWait(ctx); err != nil {
			ctx.Logger().Error("could not load the x-consensus commit wait",
				"module", consensustypes.ModuleName, "err", err)
		}
	}
	return res
}

// LoadHeight loads a particular height
func (app *NibiruApp) LoadHeight(height int64) error {
	return app.LoadVersion(height)
}

func (app *NibiruApp) RegisterNodeService(clientCtx client.Context) {
	node.RegisterNodeService(clientCtx, app.GRPCQueryRouter())
}

// ModuleAccountAddrs returns all the app's module account addresses.
func (app *NibiruApp) ModuleAccountAddrs() map[string]bool {
	modAccAddrs := make(map[string]bool)
	for acc := range maccPerms {
		modAccAddrs[authtypes.NewModuleAddress(acc).String()] = true
	}

	return modAccAddrs
}

// LegacyAmino returns SimApp's amino codec.
//
// NOTE: This is solely to be used for testing purposes as it may be desirable
// for modules to register their own custom testing types.
func (app *NibiruApp) LegacyAmino() *codec.LegacyAmino {
	return app.legacyAmino
}

// AppCodec returns SimApp's app codec.
//
// NOTE: This is solely to be used for testing purposes as it may be desirable
// for modules to register their own custom testing types.
func (app *NibiruApp) AppCodec() codec.Codec {
	return app.appCodec
}

// InterfaceRegistry returns App's InterfaceRegistry
func (app *NibiruApp) InterfaceRegistry() codectypes.InterfaceRegistry {
	return app.interfaceRegistry
}

// GetKey returns the KVStoreKey for the provided store key.
//
// NOTE: This is solely to be used for testing purposes.
func (app *NibiruApp) GetKey(storeKey string) *storetypes.KVStoreKey {
	return app.keys[storeKey]
}

func (app *NibiruApp) kvStoreKeys() map[string]*storetypes.KVStoreKey {
	return app.keys
}

// GetStoreKeys returns every mounted store key.
func (app *NibiruApp) GetStoreKeys() []storetypes.StoreKey {
	var keys []storetypes.StoreKey
	for _, k := range app.keys {
		keys = append(keys, k)
	}
	for _, k := range app.tkeys {
		keys = append(keys, k)
	}
	for _, k := range app.memKeys {
		keys = append(keys, k)
	}
	return keys
}

// UnsafeFindStoreKey returns the mounted store key with the given name, or
// nil. Use it only in tests.
func (app *NibiruApp) UnsafeFindStoreKey(name string) storetypes.StoreKey {
	for _, k := range app.GetStoreKeys() {
		if k.Name() == name {
			return k
		}
	}
	return nil
}

// Configurator returns the configurator that module services and migrations
// were registered with.
func (app *NibiruApp) Configurator() module.Configurator {
	return app.configurator
}

// registerRuntimeServices registers the AutoCLI and reflection query services
// that client tooling reads.
func (app *NibiruApp) registerRuntimeServices() error {
	autocliv1.RegisterQueryServer(app.GRPCQueryRouter(), services.NewAutoCLIQueryService(app.ModuleManager.Modules))
	reflectionSvc, err := services.NewReflectionService()
	if err != nil {
		return err
	}
	reflectionv1.RegisterReflectionServiceServer(app.GRPCQueryRouter(), reflectionSvc)
	return nil
}

// getSubspace returns a param subspace for a given module name.
//
// NOTE: This is solely to be used for testing purposes.
func (app *NibiruApp) getSubspace(moduleName string) paramstypes.Subspace {
	subspace, ok := app.paramsKeeper.GetSubspace(moduleName)
	if !ok {
		panic(fmt.Errorf("failed to get subspace for module: %s", moduleName))
	}
	return subspace
}

// SimulationManager implements the SimulationApp interface
func (app *NibiruApp) SimulationManager() *module.SimulationManager {
	return app.sm
}

// RegisterAPIRoutes registers all application module routes with the provided
// API server.
func (app *NibiruApp) RegisterAPIRoutes(apiSvr *api.Server, apiConfig config.APIConfig) {
	clientCtx := apiSvr.ClientCtx
	// Register new tx routes from grpc-gateway.
	authtx.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)
	// Register new tendermint queries routes from grpc-gateway.
	tmservice.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register legacy and grpc-gateway routes for all modules.
	ModuleBasics.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// register swagger API from root so that other applications can override easily
	if apiConfig.Swagger {
		RegisterSwaggerAPI(clientCtx, apiSvr.Router)
	}
}

// RegisterTxService implements the Application.RegisterTxService method.
func (app *NibiruApp) RegisterTxService(clientCtx client.Context) {
	authtx.RegisterTxService(
		app.GRPCQueryRouter(), clientCtx,
		app.Simulate, app.interfaceRegistry)
}

// RegisterTendermintService implements the Application.RegisterTendermintService method.
func (app *NibiruApp) RegisterTendermintService(clientCtx client.Context) {
	tmservice.RegisterTendermintService(
		clientCtx,
		app.GRPCQueryRouter(),
		app.interfaceRegistry,
		app.Query,
	)
}

// ------------------------------------------------------------------------
// Functions for ibc-go TestingApp
// ------------------------------------------------------------------------

/* GetBaseApp, GetStakingKeeper, GetIBCKeeper, and GetScopedIBCKeeper are part
   of the implementation of the TestingApp interface
*/

func (app *NibiruApp) GetBaseApp() *baseapp.BaseApp {
	return app.BaseApp
}

func (app *NibiruApp) GetStakingKeeper() *stakingkeeper.Keeper {
	return app.StakingKeeper
}

func (app *NibiruApp) GetIBCKeeper() *ibckeeper.Keeper {
	return app.IbcKeeper
}

// These keeper getters satisfy the first-party Wasm IBC test harness interface.
// Production code should prefer direct field access on NibiruApp.
func (app *NibiruApp) GetWasmKeeper() wasmkeeper.Keeper {
	return app.WasmKeeper
}

func (app *NibiruApp) GetBankKeeper() bankkeeper.Keeper {
	return app.BankKeeper
}

func (app *NibiruApp) GetAccountKeeper() authkeeper.AccountKeeper {
	return app.AccountKeeper
}

func (app *NibiruApp) GetTransferKeeper() ibctransferkeeper.Keeper {
	return app.ibcTransferKeeper
}

func (app *NibiruApp) GetScopedIBCKeeper() capabilitykeeper.ScopedKeeper {
	return app.ScopedIBCKeeper
}

/* EncodingConfig specifies the concrete encoding types to use for a given app.
   This is provided for compatibility between protobuf and amino implementations. */

func (app *NibiruApp) GetTxConfig() client.TxConfig {
	return app.txConfig
}

// ------------------------------------------------------------------------
// Else
// ------------------------------------------------------------------------

// RegisterSwaggerAPI registers swagger route with API Server
func RegisterSwaggerAPI(ctx client.Context, rtr *mux.Router) {
	statikFS, err := fs.New()
	if err != nil {
		panic(err)
	}

	staticServer := http.FileServer(statikFS)
	rtr.PathPrefix("/swagger/").Handler(http.StripPrefix("/swagger/", staticServer))
}
