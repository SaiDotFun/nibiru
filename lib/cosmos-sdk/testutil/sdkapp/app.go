// Package sdkapp runs SDK module tests with the SDK ante handler, genesis
// accounts and staking defaults. Nibiru uses different settings in all three.
package sdkapp

import (
	"encoding/json"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keys/secp256k1"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module"
	moduletestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/ante"
	authkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/keeper"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/vesting"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank"
	bankkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/keeper"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability"
	capabilitykeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/consensus"
	consensuskeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/consensus/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution"
	distributionkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence"
	evidencekeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/genutil"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov"
	govkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/keeper"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1beta1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing"
	slashingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking"
	stakingkeeper "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/keeper"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	nibank "github.com/NibiruChain/nibiru/v2/x/bank"
	nibankkeeper "github.com/NibiruChain/nibiru/v2/x/bank/keeper"
	"github.com/NibiruChain/nibiru/v2/x/mint"
)

type App struct {
	*baseapp.BaseApp
	moduletestutil.TestEncodingConfig
	Keys             map[string]*storetypes.KVStoreKey
	AccountKeeper    authkeeper.AccountKeeper
	BankKeeper       bankkeeper.Keeper
	NibiruBankKeeper nibankkeeper.Keeper
	StakingKeeper    *stakingkeeper.Keeper
	DistrKeeper      distributionkeeper.Keeper
	SlashingKeeper   slashingkeeper.Keeper
	GovKeeper        *govkeeper.Keeper
	CapabilityKeeper *capabilitykeeper.Keeper
	EvidenceKeeper   evidencekeeper.Keeper
	basics           module.BasicManager
}

type Config struct {
	GenesisAccounts []sims.GenesisAccount
	ValidatorSet    *cmttypes.ValidatorSet
	AtGenesis       bool
	NibiruBank      bool
	BaseAppOption   func(*baseapp.BaseApp)
}

func New(t testing.TB) *App {
	t.Helper()
	return NewWithConfig(t, Config{})
}

func NewWithConfig(t testing.TB, cfg Config) *App {
	t.Helper()
	app := build(cfg)
	vals := cfg.ValidatorSet
	if vals == nil {
		var err error
		vals, err = sims.CreateRandomValidatorSet()
		require.NoError(t, err)
	}
	if cfg.GenesisAccounts == nil {
		priv := secp256k1.GenPrivKey()
		acc := authtypes.NewBaseAccount(priv.PubKey().Address().Bytes(), priv.PubKey(), 0, 0)
		cfg.GenesisAccounts = []sims.GenesisAccount{{GenesisAccount: acc, Coins: sdk.NewCoins(sdk.NewInt64Coin(sdk.DefaultBondDenom, 100000000000000))}}
	}
	var accounts []authtypes.GenesisAccount
	var balances []banktypes.Balance
	for _, a := range cfg.GenesisAccounts {
		accounts = append(accounts, a.GenesisAccount)
		balances = append(balances, banktypes.Balance{Address: a.GenesisAccount.GetAddress().String(), Coins: a.Coins})
	}
	genesis, err := sims.GenesisStateWithValSet(app.Codec, app.basics.DefaultGenesis(app.Codec), vals, accounts, balances...)
	require.NoError(t, err)
	state, err := json.Marshal(genesis)
	require.NoError(t, err)
	app.InitChain(abci.RequestInitChain{ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: state})
	if !cfg.AtGenesis {
		app.Commit()
		app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{
			Height: app.LastBlockHeight() + 1, AppHash: app.LastCommitID().Hash,
			ValidatorsHash: vals.Hash(), NextValidatorsHash: vals.Hash(),
		}})
	}
	return app
}

func encoding() (moduletestutil.TestEncodingConfig, module.BasicManager) {
	basics := []module.AppModuleBasic{
		auth.AppModuleBasic{}, bank.AppModuleBasic{}, staking.AppModuleBasic{},
		distribution.AppModuleBasic{}, slashing.AppModuleBasic{}, evidence.AppModuleBasic{},
		consensus.AppModuleBasic{}, gov.AppModuleBasic{}, capability.AppModuleBasic{},
		vesting.AppModuleBasic{}, genutil.AppModuleBasic{},
	}
	return moduletestutil.MakeTestEncodingConfig(basics...), module.NewBasicManager(basics...)
}

func build(cfg Config) *App {
	enc, bm := encoding()
	app := &App{
		BaseApp:            baseapp.NewBaseApp("sdk-test", log.NewNopLogger(), dbm.NewMemDB(), enc.TxConfig.TxDecoder()),
		TestEncodingConfig: enc,
		basics:             bm,
	}
	if cfg.BaseAppOption != nil {
		cfg.BaseAppOption(app.BaseApp)
	}
	app.SetInterfaceRegistry(enc.InterfaceRegistry)
	app.SetTxEncoder(enc.TxConfig.TxEncoder())
	keys := sdk.NewKVStoreKeys("auth", "bank", "staking", "distribution", "slashing", "evidence", "consensus", "gov", "capability")
	app.Keys = keys
	app.MountKVStores(keys)
	mem := storetypes.NewMemoryStoreKey("memory:capability")
	app.MountStores(mem)
	perms := map[string][]string{
		authtypes.FeeCollectorName:     nil,
		"distribution":                 nil,
		mint.ModuleName:                {authtypes.Minter},
		stakingtypes.BondedPoolName:    {authtypes.Burner, authtypes.Staking},
		stakingtypes.NotBondedPoolName: {authtypes.Burner, authtypes.Staking},
		govtypes.ModuleName:            {authtypes.Burner},
	}
	blocked := make(map[string]bool)
	for name := range perms {
		blocked[authtypes.NewModuleAddress(name).String()] = true
	}
	authority := authtypes.NewModuleAddress(govtypes.ModuleName).String()
	cdc := app.Codec
	ak := authkeeper.NewAccountKeeper(cdc, keys["auth"], authtypes.ProtoBaseAccount, perms, sdk.GetConfig().GetBech32AccountAddrPrefix(), authority)
	bk := bankkeeper.NewBaseKeeper(cdc, keys["bank"], ak, blocked, authority)
	var bankModule module.AppModule = bank.NewAppModule(cdc, bk, ak, nil)
	// The two bank modules share a store format. Route bank messages through
	// the Nibiru implementation when testing its send restrictions.
	if cfg.NibiruBank {
		transient := storetypes.NewTransientStoreKey("transient:bank")
		app.MountStores(transient)
		app.NibiruBankKeeper = nibankkeeper.NewBaseKeeper(cdc, keys["bank"], transient, ak, blocked, authority)
		bankModule = nibank.NewAppModule(cdc, app.NibiruBankKeeper, ak, nil)
	}
	sk := stakingkeeper.NewKeeper(cdc, keys["staking"], ak, bk, authority)
	dk := distributionkeeper.NewKeeper(cdc, keys["distribution"], ak, bk, sk, authtypes.FeeCollectorName, authority)
	slash := slashingkeeper.NewKeeper(cdc, app.Amino, keys["slashing"], sk, authority)
	sk.SetHooks(stakingtypes.NewMultiStakingHooks(dk.Hooks(), slash.Hooks()))
	gk := govkeeper.NewKeeper(cdc, keys["gov"], ak, bk, sk, app.MsgServiceRouter(), govtypes.DefaultConfig(), authority)
	gk.SetLegacyRouter(v1beta1.NewRouter().AddRoute(govtypes.RouterKey, v1beta1.ProposalHandler))
	app.AccountKeeper, app.BankKeeper, app.StakingKeeper, app.GovKeeper = ak, bk, sk, gk
	app.DistrKeeper, app.SlashingKeeper = dk, slash
	app.CapabilityKeeper = capabilitykeeper.NewKeeper(cdc, keys["capability"], mem)
	app.EvidenceKeeper = *evidencekeeper.NewKeeper(cdc, keys["evidence"], sk, slash)
	ck := consensuskeeper.NewKeeper(cdc, keys["consensus"], authority)
	app.SetParamStore(&ck)
	mm := module.NewManager(
		auth.NewAppModule(cdc, ak, nil, nil),
		bankModule,
		distribution.NewAppModule(cdc, dk, ak, bk, sk, nil),
		staking.NewAppModule(cdc, sk, ak, bk, nil),
		slashing.NewAppModule(cdc, slash, ak, bk, sk, nil),
		gov.NewAppModule(cdc, gk, ak, bk, nil),
		evidence.NewAppModule(app.EvidenceKeeper),
		capability.NewAppModule(cdc, *app.CapabilityKeeper, false),
		consensus.NewAppModule(cdc, ck),
		genutil.NewAppModule(ak, sk, app.DeliverTx, app.TxConfig),
	)
	mm.RegisterServices(module.NewConfigurator(cdc, app.MsgServiceRouter(), app.GRPCQueryRouter()))
	app.SetInitChainer(func(ctx sdk.Context, req abci.RequestInitChain) abci.ResponseInitChain {
		var genesis map[string]json.RawMessage
		if err := json.Unmarshal(req.AppStateBytes, &genesis); err != nil {
			panic(err)
		}
		return mm.InitGenesis(ctx, cdc, genesis)
	})
	app.SetBeginBlocker(mm.BeginBlock)
	app.SetEndBlocker(mm.EndBlock)
	handler, err := ante.NewAnteHandler(ante.HandlerOptions{
		AccountKeeper:   ak,
		BankKeeper:      bk,
		SignModeHandler: app.TxConfig.SignModeHandler(),
		SigGasConsumer:  ante.DefaultSigVerificationGasConsumer,
	})
	if err != nil {
		panic(err)
	}
	app.SetAnteHandler(handler)
	if err := app.LoadLatestVersion(); err != nil {
		panic(err)
	}
	return app
}

// NextBlock commits the current block and starts the next one after jumpTime.
func NextBlock(app *App, ctx sdk.Context, jumpTime time.Duration) sdk.Context {
	app.EndBlock(sdk.RequestEndBlock{Height: ctx.BlockHeight()})
	app.Commit()
	header := tmproto.Header{Height: ctx.BlockHeight() + 1, Time: ctx.BlockTime().Add(jumpTime)}
	app.BeginBlock(sdk.RequestBeginBlock{Header: header})
	return app.NewUncachedContext(false, header)
}
