package simapp_test

import (
	"encoding/json"
	"fmt"
	"math/rand"
	"os"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	simtestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	simtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/simulation"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	vesting "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/vesting/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	capabilitytypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/capability/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	evidencetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/evidence/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	paramtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/params/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/simulation"
	simcli "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/simulation/client/cli"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/epochs"
	"github.com/NibiruChain/nibiru/v2/x/mint"
	oracletypes "github.com/NibiruChain/nibiru/v2/x/oracle/types"
	"github.com/NibiruChain/nibiru/v2/x/sudo"
	tokenfactorytypes "github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"
)

// SimAppChainID hardcoded chainID for simulation
const SimAppChainID = "simulation-app"

func init() {
	// We call GetSimulatorFlags here in order to set the value for
	// 'simcli.FlagEnabledValue', which enables simulations
	simcli.GetSimulatorFlags()
}

func TestFullAppSimulation(t *testing.T) {
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	db, dir, logger, skip, err := simtestutil.SetupSimulation(config, "goleveldb-app-sim", "Simulation", simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	if skip {
		t.Skip("skipping application simulation")
	}
	require.NoError(t, err, "simulation setup failed")

	defer func() {
		require.NoError(t, db.Close())
		require.NoError(t, os.RemoveAll(dir))
	}()

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = app.DefaultNodeHome
	appOptions[server.FlagInvCheckPeriod] = simcli.FlagPeriodValue

	app := app.NewNibiruApp(logger, db, nil, true, appOptions, baseapp.SetChainID(SimAppChainID))
	// Registers interfaces and types that are expected by default in the Cosmos-SDK
	// even if they are disabled on Nibiru. This is the case for x/vesting Cosmos-SDK
	// module.
	vesting.RegisterInterfaces(app.InterfaceRegistry())
	require.Equal(t, "Nibiru", app.Name())
	appCodec := app.AppCodec()

	// run randomized simulation
	_, simParams, simErr := simulation.SimulateFromSeed(
		t,
		os.Stdout,
		app.BaseApp,
		AppStateFn(appCodec, app.SimulationManager()),
		simtypes.RandomAccounts,
		simtestutil.SimulationOperations(app, appCodec, config),
		app.ModuleAccountAddrs(),
		config,
		appCodec,
	)

	// export state and simParams before the simulation error is checked
	err = simtestutil.CheckExportSimulation(app, config, simParams)
	require.NoError(t, err)
	require.NoError(t, simErr)

	if config.Commit {
		simtestutil.PrintStats(db)
	}
}

// Tests that the app state hash is deterministic when the operations are run
func TestAppStateDeterminism(t *testing.T) {
	if !simcli.FlagEnabledValue {
		t.Skip("skipping application simulation")
	}

	config := simcli.NewConfigFromFlags()
	config.InitialBlockHeight = 1
	config.ExportParamsPath = ""
	config.OnOperation = false
	config.AllInvariants = false
	config.ChainID = SimAppChainID
	numSeeds := 3
	numTimesToRunPerSeed := 5

	appHashList := make([]json.RawMessage, numTimesToRunPerSeed)
	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = app.DefaultNodeHome
	appOptions[server.FlagInvCheckPeriod] = simcli.FlagPeriodValue

	for i := 0; i < numSeeds; i++ {
		config.Seed = rand.Int63()

		for j := 0; j < numTimesToRunPerSeed; j++ {
			db := dbm.NewMemDB()
			logger := log.NewNopLogger()

			app := app.NewNibiruApp(logger, db, nil, true, appOptions, baseapp.SetChainID(SimAppChainID))
			// Registers interfaces and types that are expected by default in the Cosmos-SDK
			// even if they are disabled on Nibiru. This is the case for x/vesting Cosmos-SDK
			// module.
			vesting.RegisterInterfaces(app.InterfaceRegistry())
			appCodec := app.AppCodec()

			fmt.Printf(
				"running non-determinism simulation; seed %d: %d/%d, attempt: %d/%d\n",
				config.Seed, i+1, numSeeds, j+1, numTimesToRunPerSeed,
			)

			_, _, err := simulation.SimulateFromSeed(
				t,
				os.Stdout,
				app.BaseApp,
				AppStateFn(appCodec, app.SimulationManager()),
				simtypes.RandomAccounts,
				simtestutil.SimulationOperations(app, appCodec, config),
				app.ModuleAccountAddrs(),
				config,
				appCodec,
			)
			require.NoError(t, err)

			if config.Commit {
				simtestutil.PrintStats(db)
			}

			appHash := app.LastCommitID().Hash
			appHashList[j] = appHash

			if j != 0 {
				require.Equal(
					t, string(appHashList[0]), string(appHashList[j]),
					"non-determinism in seed %d: %d/%d, attempt: %d/%d\n", config.Seed, i+1, numSeeds, j+1, numTimesToRunPerSeed,
				)
			}
		}
	}
}

func TestAppImportExport(t *testing.T) {
	if !simcli.FlagEnabledValue {
		t.Skip("skipping application import/export simulation")
	}
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	oldApp, exported := simulateAndExport(t, &config, false)

	fmt.Printf("importing genesis...\n")
	newApp := newSimApp(t, config, "goleveldb-app-sim-2", "Simulation-2")

	var genesisState app.GenesisState
	require.NoError(t, json.Unmarshal(exported.AppState, &genesisState))

	ctxA := oldApp.NewContext(true, tmproto.Header{Height: oldApp.LastBlockHeight()})
	ctxB := newApp.NewContext(true, tmproto.Header{Height: oldApp.LastBlockHeight()})
	newApp.ModuleManager.InitGenesis(ctxB, oldApp.AppCodec(), genesisState)
	require.NoError(t, newApp.InflationKeeper.InitContract(ctxB, false))
	newApp.StoreConsensusParams(ctxB, exported.ConsensusParams)

	// AddEpochInfo restarts every epoch at the import height by design. Expect
	// that height, so that all other epoch fields are still compared.
	for _, epoch := range oldApp.EpochsKeeper.AllEpochInfos(ctxA) {
		epoch.CurrentEpochStartHeight = ctxB.BlockHeight()
		oldApp.EpochsKeeper.Epochs.Insert(ctxA, epoch.Identifier, epoch)
	}
	// The export writes out the default zero gas actors if none are stored. Reads
	// use the same default, so an unset item and a stored default are equal.
	oldApp.SudoKeeper.ZeroGasActors.Set(ctxA,
		oldApp.SudoKeeper.ZeroGasActors.GetOr(ctxA, sudo.DefaultZeroGasActors()))

	fmt.Printf("comparing stores...\n")

	// Prefixes to skip, because their order may change or they are not exported.
	storeSkipPrefixes := []struct {
		name     string
		prefixes [][]byte
	}{
		{authtypes.StoreKey, nil},
		{
			stakingtypes.StoreKey,
			[][]byte{
				stakingtypes.UnbondingQueueKey, stakingtypes.RedelegationQueueKey, stakingtypes.ValidatorQueueKey,
				stakingtypes.HistoricalInfoKey, stakingtypes.UnbondingIDKey, stakingtypes.UnbondingIndexKey, stakingtypes.UnbondingTypeKey, stakingtypes.ValidatorUpdatesKey,
			},
		},
		{slashingtypes.StoreKey, nil},
		{distrtypes.StoreKey, nil},
		{banktypes.StoreKey, [][]byte{banktypes.BalancesPrefix}},
		{paramtypes.StoreKey, nil},
		{govtypes.StoreKey, nil},
		{evidencetypes.StoreKey, nil},
		{capabilitytypes.StoreKey, nil},
		{epochs.StoreKey, nil},
		{mint.StoreKey, nil},
		{oracletypes.StoreKey, nil},
		{sudo.StoreKey, nil},
		{tokenfactorytypes.StoreKey, nil},
	}

	oldKeys, newKeys := kvStoreKeys(oldApp), kvStoreKeys(newApp)
	for _, store := range storeSkipPrefixes {
		require.Contains(t, oldKeys, store.name)
		require.Contains(t, newKeys, store.name)
		failedKVAs, failedKVBs := sdk.DiffKVStores(
			ctxA.KVStore(oldKeys[store.name]), ctxB.KVStore(newKeys[store.name]), store.prefixes)

		fmt.Printf("compared store %s: %d different key/value pairs\n", store.name, len(failedKVAs))
		// Keep going after a difference, so that one run reports every store.
		for i := range failedKVAs {
			t.Errorf("store %s differs:\n  exported %X => %X\n  imported %X => %X", store.name,
				failedKVAs[i].Key, failedKVAs[i].Value, failedKVBs[i].Key, failedKVBs[i].Value)
		}
	}
}

// kvStoreKeys returns all KV store keys of an app by name. Unlike
// [app.NibiruApp.GetKey], it includes the stores of the SDK modules.
func kvStoreKeys(simApp *app.NibiruApp) map[string]storetypes.StoreKey {
	keys := make(map[string]storetypes.StoreKey)
	for _, key := range simApp.GetStoreKeys() {
		if _, ok := key.(*storetypes.KVStoreKey); ok {
			keys[key.Name()] = key
		}
	}
	return keys
}

// maxExportSeeds bounds how many consecutive seeds simulateAndExport tries.
const maxExportSeeds = 20

// simulateAndExport runs the simulation from config.Seed and exports its state,
// optionally prepared for a restart at height zero.
//
// Simulated double-sign evidence tombstones validators for good, and params.json
// disables MsgCreateValidator, so some seeds legitimately end with no bonded
// validators. InitChain rejects such a genesis. In that case, this function moves
// config.Seed to the next seed, so that callers always import a real state.
func simulateAndExport(t *testing.T, config *simtypes.Config, forZeroHeight bool) (*app.NibiruApp, servertypes.ExportedApp) {
	for range maxExportSeeds {
		oldApp := newSimApp(t, *config, "goleveldb-app-sim", "Simulation")
		appCodec := oldApp.AppCodec()

		_, simParams, simErr := simulation.SimulateFromSeed(
			t,
			os.Stdout,
			oldApp.BaseApp,
			AppStateFn(appCodec, oldApp.SimulationManager()),
			simtypes.RandomAccounts,
			simtestutil.SimulationOperations(oldApp, appCodec, *config),
			oldApp.ModuleAccountAddrs(),
			*config,
			appCodec,
		)

		// export state and simParams before the simulation error is checked
		err := simtestutil.CheckExportSimulation(oldApp, *config, simParams)
		require.NoError(t, err)
		require.NoError(t, simErr)

		// Read the bonded validators first, because the export changes staking state.
		ctx := oldApp.NewContext(true, tmproto.Header{Height: oldApp.LastBlockHeight()})
		bonded := oldApp.StakingKeeper.GetLastValidators(ctx)

		fmt.Printf("exporting genesis...\n")
		exported, err := oldApp.ExportAppStateAndValidators(forZeroHeight, []string{}, []string{})
		require.NoError(t, err)
		require.Lenf(t, exported.Validators, len(bonded), "seed %d: export changed the bonded validators", config.Seed)
		for i, val := range bonded {
			consAddr, err := val.GetConsAddr()
			require.NoError(t, err)
			require.Equal(t, consAddr.Bytes(), exported.Validators[i].Address.Bytes())
		}
		if len(bonded) > 0 {
			return oldApp, exported
		}

		fmt.Printf("seed %d ended with no bonded validators, trying the next seed\n", config.Seed)
		config.Seed++
	}

	require.FailNowf(t, "no state to import", "%d consecutive seeds ended with no bonded validators", maxExportSeeds)
	return nil, servertypes.ExportedApp{}
}

// newSimApp returns an app on a temporary database that lasts until the test ends.
func newSimApp(t *testing.T, config simtypes.Config, dirPrefix, dbName string) *app.NibiruApp {
	db, dir, logger, _, err := simtestutil.SetupSimulation(config, dirPrefix, dbName, simcli.FlagVerboseValue, simcli.FlagEnabledValue)
	require.NoError(t, err, "simulation setup failed")
	t.Cleanup(func() {
		require.NoError(t, db.Close())
		require.NoError(t, os.RemoveAll(dir))
	})

	appOptions := make(simtestutil.AppOptionsMap, 0)
	appOptions[flags.FlagHome] = t.TempDir()
	appOptions[server.FlagInvCheckPeriod] = simcli.FlagPeriodValue

	simApp := app.NewNibiruApp(logger, db, nil, true, appOptions, baseapp.SetChainID(SimAppChainID))
	// Registers interfaces and types that are expected by default in the Cosmos-SDK
	// even if they are disabled on Nibiru. This is the case for x/vesting Cosmos-SDK
	// module.
	vesting.RegisterInterfaces(simApp.InterfaceRegistry())
	require.Equal(t, "Nibiru", simApp.Name())
	return simApp
}

func TestAppSimulationAfterImport(t *testing.T) {
	if !simcli.FlagEnabledValue {
		t.Skip("skipping application simulation after import")
	}
	config := simcli.NewConfigFromFlags()
	config.ChainID = SimAppChainID

	oldApp, exported := simulateAndExport(t, &config, true)

	// Start the imported chain when the exported one ended, so that time-based
	// state such as unbonding queues and epochs stays valid.
	lastCtx, err := oldApp.CreateQueryContext(0, false)
	require.NoError(t, err)

	fmt.Printf("importing genesis...\n")
	newApp := newSimApp(t, config, "goleveldb-app-sim-2", "Simulation-2")

	// SimulateFromSeed calls InitChain itself. Importing here first would have no
	// effect, because that second InitChain replaces the uncommitted state.
	// config.Seed generates the same accounts as the exported simulation.
	importState := func(_ *rand.Rand, accs []simtypes.Account, _ simtypes.Config,
	) (json.RawMessage, []simtypes.Account, string, time.Time) {
		return exported.AppState, accs, SimAppChainID, lastCtx.BlockTime()
	}

	_, _, err = simulation.SimulateFromSeed(
		t,
		os.Stdout,
		newApp.BaseApp,
		importState,
		simtypes.RandomAccounts, // Replace with own random account function if using keys other than secp256k1
		simtestutil.SimulationOperations(newApp, newApp.AppCodec(), config),
		newApp.ModuleAccountAddrs(),
		config,
		oldApp.AppCodec(),
	)
	require.NoError(t, err)
}
