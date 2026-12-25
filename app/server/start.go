package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"runtime/pprof"
	"strings"
	"syscall"
	"time"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	"github.com/NibiruChain/nibiru/v2/app/server/dbconvert"
	"github.com/NibiruChain/nibiru/v2/app/server/flatshadow"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm/indexer"
	"github.com/NibiruChain/nibiru/v2/evm/jsonrpc"

	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keyring"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/telemetry"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/spf13/cobra"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	dbm "github.com/cometbft/cometbft-db"

	abciserver "github.com/NibiruChain/nibiru/v2/bft/abci/server"
	tcmd "github.com/NibiruChain/nibiru/v2/bft/cmd/nibiru-bft/commands"
	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmos "github.com/NibiruChain/nibiru/v2/bft/libs/os"
	"github.com/NibiruChain/nibiru/v2/bft/node"
	"github.com/NibiruChain/nibiru/v2/bft/p2p"
	pvm "github.com/NibiruChain/nibiru/v2/bft/privval"
	"github.com/NibiruChain/nibiru/v2/bft/proxy"
	"github.com/NibiruChain/nibiru/v2/bft/rpc/client/local"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/rosetta"
	crgserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/rosetta/lib/server"

	ethmetricsexp "github.com/ethereum/go-ethereum/metrics/exp"

	sdkioerrors "cosmossdk.io/errors"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/api"
	serverconfig "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
	servergrpc "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/grpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
)

// StartOptions defines options that can be customized in `StartCmd`
type StartOptions struct {
	AppCreator      types.AppCreator
	DefaultNodeHome string
}

// NewDefaultStartOptions use the default db opener provided in tm-db.
func NewDefaultStartOptions(appCreator types.AppCreator, defaultNodeHome string) StartOptions {
	return StartOptions{
		AppCreator:      appCreator,
		DefaultNodeHome: defaultNodeHome,
	}
}

// StartCmd runs the service passed in, either stand-alone or in-process with
// Tendermint.
func StartCmd(opts StartOptions) *cobra.Command {
	cmd := &cobra.Command{
		Use:   "start",
		Short: "Run the full node",
		Long: `Run the full node application with Tendermint in or out of process. By
default, the application will run with Tendermint in process.

Pruning options can be provided via the '--pruning' flag or alternatively with '--pruning-keep-recent',
'pruning-keep-every', and 'pruning-interval' together.

For '--pruning' the options are as follows:

default: the last 100 states are kept in addition to every 500th state; pruning at 10 block intervals
nothing: all historic states will be saved, nothing will be deleted (i.e. archiving node)
everything: all saved states will be deleted, storing only the current state; pruning at 10 block intervals
custom: allow pruning options to be manually specified through 'pruning-keep-recent', 'pruning-keep-every', and 'pruning-interval'

Node halting configurations exist in the form of two flags: '--halt-height' and '--halt-time'. During
the ABCI Commit phase, the node will check if the current block height is greater than or equal to
the halt-height or if the current block time is greater than or equal to the halt-time. If so, the
node will attempt to gracefully shutdown and the block will not be committed. In addition, the node
will not be able to commit subsequent blocks.

For profiling and benchmarking purposes, CPU profiling can be enabled via the '--cpu-profile' flag
which accepts a path for the resulting pprof file.
`,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			serverCtx := sdkserver.GetServerContextFromCmd(cmd)

			// Bind flags to the Context's Viper so the app construction can set
			// options accordingly.
			err := serverCtx.Viper.BindPFlags(cmd.Flags())
			if err != nil {
				return err
			}

			_, err = sdkserver.GetPruningOptionsFromFlags(serverCtx.Viper)
			return err
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			serverCtx := sdkserver.GetServerContextFromCmd(cmd)
			withTM, _ := cmd.Flags().GetBool(WithTendermint)
			chainID, err := startupChainID(serverCtx, withTM)
			if err != nil {
				return err
			}
			serverCtx.Viper.Set(flags.FlagChainID, chainID)
			vm, vmErr := wasmvm.LibwasmvmBuildInfo()
			serverCtx.Logger.Info("libwasmvm build", "chain_id", chainID, "platform", runtime.GOOS+"/"+runtime.GOARCH, "version", vm.Version, "compiler", vm.Compiler,
				"compiler_version", vm.CompilerVersion, "target", vm.Target, "metadata_error", vmErr)

			buildErr := node.MainnetPlatformError(runtime.GOOS, runtime.GOARCH)
			if buildErr == nil {
				buildErr = wasmCompilerError(mainnetWasmCompiler, vm, vmErr)
			}
			if !withTM {
				if err := node.CheckChainBuild(chainID, buildErr); err != nil {
					return err
				}
			}

			if err := checkFlatChain(serverCtx, withTM); err != nil {
				return err
			}
			if err := dbconvert.BeforeStart(serverCtx, withTM); err != nil {
				return err
			}
			if err := chooseStore(serverCtx, withTM); err != nil {
				return err
			}

			clientCtx, err := client.GetClientQueryContext(cmd)
			if err != nil {
				return err
			}
			if !withTM {
				serverCtx.Logger.Info("starting ABCI without Tendermint")
				return wrapCPUProfile(serverCtx, func() error {
					return startStandAlone(serverCtx, opts)
				})
			}

			serverCtx.Logger.Info("Unlocking keyring")

			// fire unlock precess for keyring
			keyringBackend, _ := cmd.Flags().GetString(flags.FlagKeyringBackend)
			if keyringBackend == keyring.BackendFile {
				_, err = clientCtx.Keyring.List()
				if err != nil {
					return err
				}
			}

			serverCtx.Logger.Info("starting ABCI with Tendermint")

			// amino is needed here for backwards compatibility of REST routes
			err = startInProcess(serverCtx, clientCtx, opts, buildErr)
			if errCode, ok := err.(sdkserver.ErrorCode); ok {
				serverCtx.Logger.Debug(fmt.Sprintf("received quit signal: %d", errCode.Code))
				cmd.SilenceUsage, cmd.SilenceErrors = true, true
			}
			return exitError(err)
		},
	}

	cmd.Flags().String(flags.FlagHome, opts.DefaultNodeHome, "The application home directory")
	cmd.Flags().Bool(WithTendermint, true, "Run abci app embedded in-process with tendermint")
	cmd.Flags().String(Address, "tcp://0.0.0.0:26658", "Listen address")
	cmd.Flags().String(Transport, "socket", "Transport protocol: socket, grpc")
	cmd.Flags().String(TraceStore, "", "Enable KVStore tracing to an output file")
	cmd.Flags().String(sdkserver.FlagMinGasPrices, "", "Minimum gas prices to accept for transactions; Any fee in a tx must meet this minimum (e.g. 5000unibi)") //nolint:lll
	cmd.Flags().IntSlice(sdkserver.FlagUnsafeSkipUpgrades, []int{}, "Skip a set of upgrade heights to continue the old binary")
	cmd.Flags().Uint64(sdkserver.FlagHaltHeight, 0, "Block height at which to gracefully halt the chain and shutdown the node")
	cmd.Flags().Uint64(sdkserver.FlagHaltTime, 0, "Minimum block time (in Unix seconds) at which to gracefully halt the chain and shutdown the node")
	cmd.Flags().Bool(sdkserver.FlagInterBlockCache, true, "Enable inter-block caching")
	cmd.Flags().String(CPUProfile, "", "Enable CPU profiling and write to the provided file")
	cmd.Flags().Bool(sdkserver.FlagTrace, false, "Provide full stack traces for errors in ABCI Log")
	cmd.Flags().String(sdkserver.FlagPruning, pruningtypes.PruningOptionDefault, "Pruning strategy (default|nothing|everything|custom)")
	cmd.Flags().Uint64(sdkserver.FlagPruningKeepRecent, 0, "Number of recent heights to keep on disk (ignored if pruning is not 'custom')")
	cmd.Flags().Uint64(sdkserver.FlagPruningInterval, 0, "Height interval at which pruned heights are removed from disk (ignored if pruning is not 'custom')") //nolint:lll
	cmd.Flags().Uint(sdkserver.FlagInvCheckPeriod, 0, "Assert registered invariants every N blocks")
	cmd.Flags().Uint64(sdkserver.FlagMinRetainBlocks, 0, "Minimum block height offset during ABCI commit to prune Tendermint blocks")
	cmd.Flags().String(AppDBBackend, "", "The type of database for application and snapshots databases")

	cmd.Flags().Bool(dbconvert.FlagConvert, false, "Convert GoLevelDB databases to Pebble before starting")
	cmd.Flags().Bool(flatshadow.Flag, false, "Build and follow a flat copy of the application state; the node keeps using IAVL. The copy needs 10 GiB of free disk space to start and deletes itself below 5 GiB. A slow disk delays a commit by at most 100 ms, and the last 100 commits by about 5 s in all; later blocks wait in memory. The copy is given up when 1000 blocks or 64 MiB wait there")
	cmd.Flags().Int64(flatshadow.SwitchFlag, 0, "With --"+flatshadow.Flag+": first height that runs on the flat store. The node exits with code 75 before it and switches when it is started again. A supervisor must restart it after a failure, as systemd does with Restart=on-failure or Restart=always. A node that is still catching up can exit with another failure instead; start it again as well. Keep application.db after the switch: with it and the blocks since, the node can rebuild a damaged flat store. Blocks are never pruned with min-retain-blocks = 0, so when to remove application.db is then your decision (localnet only)")
	cmd.Flags().Bool(flatshadow.CompareFlag, false, "With --"+flatshadow.SwitchFlag+": before the switch, compare the whole copy with application.db once more. The node is down meanwhile, for minutes with millions of records")
	cmd.Flags().Bool(flatshadow.OldHeightsFlag, false, "On the flat store: answer queries for heights before the switch from the node's old application.db, which must stay in place. No effect before the switch")
	cmd.Flags().Bool(flatshadow.StoreFlag, false, "Run the application on the flat store, which changes the app hash (localnet only)")

	cmd.Flags().Bool(GRPCOnly, false, "Start the node in gRPC query only mode without Tendermint process")
	cmd.Flags().Bool(GRPCEnable, config.DefaultGRPCEnable, "Define if the gRPC server should be enabled")
	cmd.Flags().String(GRPCAddress, serverconfig.DefaultGRPCAddress, "the gRPC server address to listen on")
	cmd.Flags().Bool(GRPCWebEnable, config.DefaultGRPCWebEnable, "Define if the gRPC-Web server should be enabled. (Note: gRPC must also be enabled.)")
	cmd.Flags().String(GRPCWebAddress, serverconfig.DefaultGRPCWebAddress, "The gRPC-Web server address to listen on")

	cmd.Flags().Bool(RPCEnable, config.DefaultAPIEnable, "Defines if Cosmos-sdk REST server should be enabled")
	cmd.Flags().Bool(EnabledUnsafeCors, false, "Defines if CORS should be enabled (unsafe - use it at your own risk)")

	cmd.Flags().Bool(JSONRPCEnable, config.DefaultJSONRPCEnable, "Define if the JSON-RPC server should be enabled")
	cmd.Flags().StringSlice(JSONRPCAPI, config.GetDefaultAPINamespaces(), "Defines a list of JSON-RPC namespaces that should be enabled")
	cmd.Flags().String(JSONRPCAddress, config.DefaultJSONRPCAddress, "the JSON-RPC server address to listen on")
	cmd.Flags().String(JSONWsAddress, config.DefaultJSONRPCWsAddress, "the JSON-RPC WS server address to listen on")
	cmd.Flags().Uint64(JSONRPCGasCap, config.DefaultEthCallGasLimit, "Sets the EthCall query gas ceiling and the JSON-RPC eth_estimateGas budget (0 uses the default for EthCall)")
	cmd.Flags().Float64(JSONRPCTxFeeCap, config.DefaultTxFeeCap, "Sets a cap on transaction fee that can be sent via the RPC APIs (1 = default 1 nibi)") //nolint:lll
	cmd.Flags().Int32(JSONRPCFilterCap, config.DefaultFilterCap, "Sets the global cap for total number of filters that can be created")
	cmd.Flags().Duration(JSONRPCEVMTimeout, config.DefaultEVMTimeout, "Sets a timeout used for eth_call (0=infinite)")
	cmd.Flags().Int(JSONRPCEthCallMaxConcurrent, 0, "Sets a shared concurrency limit for external eth_call and eth_estimateGas (0=disabled)")
	cmd.Flags().Duration(JSONRPCHTTPTimeout, config.DefaultHTTPTimeout, "Sets a read/write timeout for json-rpc http server (0=infinite)")
	cmd.Flags().Duration(JSONRPCHTTPIdleTimeout, config.DefaultHTTPIdleTimeout, "Sets a idle timeout for json-rpc http server (0=infinite)")
	cmd.Flags().Bool(JSONRPCAllowUnprotectedTxs, config.DefaultAllowUnprotectedTxs, "Allow for unprotected (non EIP155 signed) transactions to be submitted via the node's RPC when the global parameter is disabled") //nolint:lll
	cmd.Flags().Int32(JSONRPCLogsCap, config.DefaultLogsCap, "Sets the max number of results can be returned from single `eth_getLogs` query")
	cmd.Flags().Int32(JSONRPCBlockRangeCap, config.DefaultBlockRangeCap, "Sets the max block range allowed for `eth_getLogs` query")
	cmd.Flags().Int(JSONRPCMaxOpenConnections, config.DefaultMaxOpenConnections, "Sets the maximum number of simultaneous connections for the server listener") //nolint:lll
	cmd.Flags().Bool(JSONRPCEnableIndexer, false, "Enable the custom tx indexer for json-rpc")
	cmd.Flags().Bool(JSONRPCEnableMetrics, false, "Define if EVM rpc metrics server should be enabled")

	cmd.Flags().String(EVMTracer, config.DefaultEVMTracer, "the EVM tracer type to collect execution traces from the EVM transaction execution (json|struct|access_list|markdown)") //nolint:lll
	cmd.Flags().Uint64(EVMMaxTxGasWanted, config.DefaultMaxTxGasWanted, "the gas wanted for each eth tx returned in ante handler in check tx mode")                                 //nolint:lll

	cmd.Flags().String(TLSCertPath, "", "the cert.pem file path for the server TLS configuration")
	cmd.Flags().String(TLSKeyPath, "", "the key.pem file path for the server TLS configuration")

	cmd.Flags().Uint64(sdkserver.FlagStateSyncSnapshotInterval, 0, "State sync snapshot interval")
	cmd.Flags().Uint32(sdkserver.FlagStateSyncSnapshotKeepRecent, 2, "State sync snapshot to keep")

	// add support for all Tendermint-specific command line options
	tcmd.AddNodeFlags(cmd)
	return cmd
}

// checkFlatChain refuses the flat flags on chains that they would harm. The
// store has another app hash than the chain, so only a localnet may use it or
// switch to it. The copy changes nothing for the node, but it is untested at
// the size of mainnet and testnet. Remove it with the upgrade that activates
// the flat store.
func checkFlatChain(ctx *sdkserver.Context, embedded bool) error {
	if ctx.Viper.GetInt64(flatshadow.SwitchFlag) != 0 {
		return flatshadow.RequireLocalnet(flatshadow.SwitchFlag, ctx.Config.GenesisFile())
	}
	if ctx.Viper.GetBool(flatshadow.StoreFlag) {
		return flatshadow.RequireLocalnet(flatshadow.StoreFlag, ctx.Config.GenesisFile())
	}
	if !ctx.Viper.GetBool(flatshadow.Flag) {
		return nil
	}
	chainID := ctx.Viper.GetString(flags.FlagChainID)
	if embedded {
		genesis, err := cmttypes.GenesisDocFromFile(ctx.Config.GenesisFile())
		if err != nil {
			return fmt.Errorf("--%s: read chain ID from genesis: %w", flatshadow.Flag, err)
		}
		chainID = genesis.ChainID
	}
	if chainID == cmttypes.NibiruMainnetChainID || strings.HasPrefix(chainID, "nibiru-testnet-") {
		return fmt.Errorf("--%s cannot be used on %s yet", flatshadow.Flag, chainID)
	}
	return nil
}

// chooseStore finishes a switch to the flat store that is due, and selects that
// store for this run if the node has switched, whatever the flags say.
func chooseStore(ctx *sdkserver.Context, embedded bool) error {
	if flatshadow.ScheduledEnabled() && embedded && ctx.Viper.GetString(flags.FlagChainID) == "nibiru-localnet-0" {
		// Only the committed plan can select the test successor.
		ctx.Viper.Set(flatshadow.SwitchFlag, int64(0))
		ctx.Viper.Set(flatshadow.Flag, false)
		ctx.Viper.Set(flatshadow.StoreFlag, false)
	}
	height := ctx.Viper.GetInt64(flatshadow.SwitchFlag)
	if height != 0 && ctx.Viper.GetBool(flatshadow.StoreFlag) {
		return fmt.Errorf("--%s and --%s cannot be used together", flatshadow.StoreFlag, flatshadow.SwitchFlag)
	}
	if height != 0 && (height < 2 || !embedded) {
		return fmt.Errorf("--%s needs a height above 1 and --%s", flatshadow.SwitchFlag, WithTendermint)
	}
	dataDir := filepath.Join(ctx.Viper.GetString(flags.FlagHome), "data")
	stopCtx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	openApp := func() (dbm.DB, error) {
		return cmtcfg.OpenDBWithLogger("application", sdkserver.GetAppDBBackend(ctx.Viper), dataDir, ctx.Logger)
	}
	var flat bool
	var err error
	if flatshadow.ScheduledEnabled() {
		if !embedded || ctx.Viper.GetString(flags.FlagChainID) != "nibiru-localnet-0" || height != 0 || ctx.Viper.GetBool(flatshadow.StoreFlag) || ctx.Viper.GetBool(flatshadow.Flag) {
			return fmt.Errorf("scheduled flat upgrade requires embedded nibiru-localnet-0 without manual flat storage flags")
		}
		flat, err = flatshadow.ChooseScheduled(stopCtx, dataDir, ctx.Config.StateSync.Enable, ctx.Viper.GetIntSlice(sdkserver.FlagUnsafeSkipUpgrades), openApp, ctx.Logger)
		if flat && err == nil {
			ctx.Viper.Set(flatshadow.OldHeightsFlag, true)
		}
	} else {
		flat, err = flatshadow.ChooseStore(stopCtx, dataDir, height, ctx.Viper.GetBool(flatshadow.CompareFlag), openApp, ctx.Logger)
	}
	if err != nil {
		return err
	}
	if flat {
		ctx.Logger.Info("this node has switched to the flat store")
		ctx.Viper.Set(flatshadow.StoreFlag, true)
		ctx.Viper.Set(flatshadow.Flag, false)
	} else if height != 0 && !ctx.Viper.GetBool(flatshadow.Flag) {
		return fmt.Errorf("--%s needs --%s", flatshadow.SwitchFlag, flatshadow.Flag)
	}
	return nil
}

// openAppDB opens the database that holds the application state.
func openAppDB(ctx *sdkserver.Context, home string) (dbm.DB, error) {
	dataDir := filepath.Join(home, "data")
	if !ctx.Viper.GetBool(flatshadow.StoreFlag) {
		// application.db is still at the height before the switch, and running
		// the next block on it would fork this node from its own state.
		if flat, err := flatshadow.OwnsStore(dataDir); err != nil {
			return nil, err
		} else if flat {
			return nil, fmt.Errorf("this node's state is in %s: start it with --%s",
				filepath.Join(dataDir, "flat.db"), flatshadow.StoreFlag)
		}
		return cmtcfg.OpenDBWithLogger("application", sdkserver.GetAppDBBackend(ctx.Viper), dataDir, ctx.Logger)
	}
	if ctx.Viper.GetBool(flatshadow.Flag) {
		return nil, fmt.Errorf("--%s and --%s cannot be used together", flatshadow.StoreFlag, flatshadow.Flag)
	}
	db, err := flatshadow.OpenStore(dataDir, ctx.Config.StateSync.Enable, ctx.Logger)
	if err != nil || !ctx.Viper.GetBool(flatshadow.OldHeightsFlag) {
		return db, err
	}
	attach := flatshadow.WithOldHeights
	if flatshadow.ScheduledEnabled() {
		attach = flatshadow.WithRetainedHistory
	}
	both, err := attach(db, dataDir)
	if err != nil && flatshadow.ScheduledEnabled() {
		ctx.Logger.Error("retained IAVL history unavailable, using flat state only", "err", err)
		return db, nil
	}
	if err != nil {
		return nil, errors.Join(err, db.Close())
	}
	return both, nil
}

// recordCleanStop lets the next start remove the originals of converted
// databases. stopErr is what the node returned: a signal is a clean stop.
func recordCleanStop(logger log.Logger, home string, stopErr error, committedBlock bool) {
	if _, stopped := stopErr.(sdkserver.ErrorCode); !stopped || !committedBlock {
		return
	}
	if err := dbconvert.MarkCleanStop(home); err != nil {
		logger.Error("failed to record the clean stop", "error", err.Error())
	}
}

func startStandAlone(ctx *sdkserver.Context, opts StartOptions) (err error) {
	addr := ctx.Viper.GetString(Address)
	transport := ctx.Viper.GetString(Transport)
	home := ctx.Viper.GetString(flags.FlagHome)

	// Registered first, so it runs after the database has closed.
	committedBlock := false
	defer func() { recordCleanStop(ctx.Logger, home, err, committedBlock) }()

	db, err := openAppDB(ctx, home)
	if err != nil {
		return err
	}

	defer func() {
		if err := db.Close(); err != nil {
			ctx.Logger.Error("error closing db", "error", err.Error())
		}
	}()

	traceWriterFile := ctx.Viper.GetString(TraceStore)
	traceWriter, err := openTraceWriter(traceWriterFile)
	if err != nil {
		return err
	}

	app := opts.AppCreator(ctx.Logger, db, traceWriter, ctx.Viper)
	if ctx.Viper.GetBool(flatshadow.StoreFlag) {
		closeStore, err := flatshadow.CloseStore(app)
		if err != nil {
			return err
		}
		defer func() { _ = closeStore() }()
	}

	conf, err := config.GetConfig(ctx.Viper)
	if err != nil {
		ctx.Logger.Error("failed to get server config", "error", err.Error())
		return err
	}

	if err := conf.ValidateBasic(); err != nil {
		ctx.Logger.Error("invalid server config", "error", err.Error())
		return err
	}
	if err := warmWasmCache(app, home); err != nil {
		return err
	}

	_, err = startTelemetry(conf)
	if err != nil {
		return err
	}

	ctx.Logger.Info("standalone ABCI app: gRPC, REST, and EVM JSON-RPC servers are not started")

	svr, err := abciserver.NewServer(addr, transport, standaloneApp{app.ABCIServer(), ctx.Viper.GetString(flags.FlagChainID)})
	if err != nil {
		return fmt.Errorf("error creating listener: %v", err)
	}

	svr.SetLogger(ctx.Logger.With("server", "abci"))

	startHeight := app.CommitMultiStore().LastCommitID().Version
	defer func() { committedBlock = app.CommitMultiStore().LastCommitID().Version > startHeight }()

	err = svr.Start()
	if err != nil {
		tmos.Exit(err.Error())
	}

	defer func() {
		if err := svr.Stop(); err != nil {
			tmos.Exit(err.Error())
		}
	}()

	// Wait for SIGINT or SIGTERM signal
	return sdkserver.WaitForQuitSignals()
}

// legacyAminoCdc is used for the legacy REST API
func startInProcess(ctx *sdkserver.Context, clientCtx client.Context, opts StartOptions, buildErr error) (err error) {
	cfg := ctx.Config
	home := cfg.RootDir
	logger := ctx.Logger

	// Closed after the last IAVL block, which can be before startup has finished.
	switchDue := make(chan struct{})

	// Registered first, so it runs after every database has closed.
	committedBlock := false
	defer func() { recordCleanStop(logger, home, err, committedBlock) }()

	db, err := openAppDB(ctx, home)
	if err != nil {
		logger.Error("failed to open DB", "error", err.Error())
		return err
	}

	defer func() {
		if err := db.Close(); err != nil {
			ctx.Logger.With("error", err).Error("error closing db")
		}
	}()

	traceWriterFile := ctx.Viper.GetString(TraceStore)
	traceWriter, err := openTraceWriter(traceWriterFile)
	if err != nil {
		logger.Error("failed to open trace writer", "error", err.Error())
		return err
	}

	conf, err := config.GetConfig(ctx.Viper)
	if err != nil {
		logger.Error("failed to get server config", "error", err.Error())
		return err
	}

	if err := conf.ValidateBasic(); err != nil {
		logger.Error("invalid server config", "error", err.Error())
		return err
	}

	app := opts.AppCreator(ctx.Logger, db, traceWriter, ctx.Viper)
	if ctx.Viper.GetBool(flatshadow.StoreFlag) {
		closeStore, err := flatshadow.CloseStore(app)
		if err != nil {
			return err
		}
		defer func() { _ = closeStore() }()
	}
	if err := warmWasmCache(app, home); err != nil {
		return err
	}

	recorder := rpcmetrics.New(prometheus.DefaultRegisterer)
	observeCtx, stopObserving := context.WithCancel(context.Background())
	defer stopObserving()
	go recorder.Run(observeCtx, logger.With("module", "observability"))
	blocks := newBlockMetrics(prometheus.DefaultRegisterer, recorder.BootID, conf.Observability.SaiContracts)
	go blocks.run(observeCtx, logger.With("module", "consensus"))

	nodeKey, err := p2p.LoadOrGenNodeKey(cfg.NodeKeyFile())
	if err != nil {
		logger.Error("failed load or gen node key", "error", err.Error())
		return err
	}

	genDocProvider := node.DefaultGenesisDocProviderFunc(cfg)

	var (
		tmNode   *node.Node
		gRPCOnly = ctx.Viper.GetBool(GRPCOnly)
	)

	if gRPCOnly {
		logger.Info("starting node in query only mode; Tendermint is disabled")
		conf.GRPC.Enable = true
		conf.JSONRPC.EnableIndexer = false
	} else {
		logger.Info("starting node with ABCI Tendermint in-process")

		if ctx.Viper.GetBool(flatshadow.Flag) {
			switchAt := ctx.Viper.GetInt64(flatshadow.SwitchFlag)
			shadow, err := flatshadow.Start(app, db, filepath.Join(home, "data"), switchAt, logger)
			if err != nil {
				return err
			}
			defer func() {
				if err := shadow.Stop(); err != nil {
					logger.Error("failed to close the flat copy", "error", err.Error())
				}
			}()
			if switchAt != 0 {
				// After the capture, so that the copy has the last block.
				if err := flatshadow.AttachGate(app, switchAt, func() {
					logger.Info("stopping to switch to the flat store; start the node again if no supervisor does", "height", switchAt, "exit_code", flatshadow.SwitchExitCode)
					if note := shadow.Note(); note != "" {
						logger.Error(note, "height", switchAt)
					}
					stopForSwitch(switchDue, switchStopLimit, os.Exit, logger)
				}); err != nil {
					return err
				}
			}
		}

		tmNode, err = node.NewNodeWithBuildCheck(
			ctx.Viper.GetString(flags.FlagChainID), buildErr,
			cfg,
			pvm.LoadOrGenFilePV(cfg.PrivValidatorKeyFile(), cfg.PrivValidatorStateFile()),
			nodeKey,
			proxy.NewLocalClientCreator(app.ABCIServer()),
			genDocProvider,
			func(db *cmtcfg.DBContext) (dbm.DB, error) {
				return cmtcfg.OpenDBWithLogger(db.ID, dbm.BackendType(db.Config.DBBackend), db.Config.DBDir(), logger)
			},
			node.DefaultMetricsProvider(cfg.Instrumentation),
			ctx.Logger.With("server", "node"),
			node.WithRPCMetrics(recorder),
			node.WithCommitObserver(blocks.observe),
			node.WithSnapshotHeader(flatshadow.SnapshotHeader(app.CommitMultiStore())),
		)
		if err != nil {
			logger.Error("failed init node", "error", err.Error())
			return orSwitch(switchDue, err)
		}

		if tmNode.StartsWithStateSync() && ctx.Viper.GetBool(flatshadow.StoreFlag) {
			if err := flatshadow.CheckJoin(app.CommitMultiStore()); err != nil {
				return err
			}
		}
		startHeight := tmNode.BlockStore().Height()
		defer func() { committedBlock = tmNode.BlockStore().Height() > startHeight }()

		if err := tmNode.Start(); err != nil {
			logger.Error("failed start tendermint server", "error", err.Error())
			return orSwitch(switchDue, err)
		}

		defer func() {
			if tmNode.IsRunning() {
				_ = tmNode.Stop()
			}
		}()
	}

	// Add the tx service to the gRPC router. We only need to register this
	// service if API or gRPC or JSONRPC is enabled, and avoid doing so in the general
	// case, because it spawns a new local tendermint RPC rpcClient.
	if (conf.API.Enable || conf.GRPC.Enable || conf.JSONRPC.Enable || conf.JSONRPC.EnableIndexer) && tmNode != nil {
		clientCtx = clientCtx.WithClient(local.New(tmNode))

		app.RegisterTxService(clientCtx)
		app.RegisterTendermintService(clientCtx)
		app.RegisterNodeService(clientCtx)
	}

	metrics, err := startTelemetry(conf)
	if err != nil {
		return err
	}

	// Enable metrics if JSONRPC is enabled and --metrics is passed
	// Flag not added in config to avoid user enabling in config without passing in CLI
	if conf.JSONRPC.Enable && ctx.Viper.GetBool(JSONRPCEnableMetrics) {
		ethmetricsexp.Setup(conf.JSONRPC.MetricsAddress)
	}

	var evmIdxer eth.EVMTxIndexer
	if conf.JSONRPC.EnableIndexer {
		idxDB, err := cmtcfg.OpenDBWithLogger("evmindexer", sdkserver.GetAppDBBackend(ctx.Viper), filepath.Join(home, "data"), logger)
		if err != nil {
			logger.Error("failed to open evm indexer DB", "error", err.Error())
			return err
		}
		evmTxIndexer, evmIndexerService, err := OpenEVMIndexer(ctx, idxDB, clientCtx)
		if err != nil {
			logger.Error("failed starting evm indexer service", "error", err.Error())
			return err
		}
		evmIdxer = evmTxIndexer
		defer func() {
			if err := evmIndexerService.Stop(); err != nil {
				ctx.Logger.Error("failed to stop evm indexer service", "error", err.Error())
			}
		}()
	}

	if conf.API.Enable || conf.JSONRPC.Enable {
		genDoc, err := genDocProvider()
		if err != nil {
			return err
		}

		clientCtx = clientCtx.
			WithHomeDir(home).
			WithChainID(genDoc.ChainID)

		// Set `GRPCClient` to `clientCtx` to enjoy concurrent grpc query.
		// only use it if gRPC server is enabled.
		if conf.GRPC.Enable {
			_, port, err := net.SplitHostPort(conf.GRPC.Address)
			if err != nil {
				return sdkioerrors.Wrapf(err, "invalid grpc address %s", conf.GRPC.Address)
			}

			maxSendMsgSize := conf.GRPC.MaxSendMsgSize
			if maxSendMsgSize == 0 {
				maxSendMsgSize = serverconfig.DefaultGRPCMaxSendMsgSize
			}

			maxRecvMsgSize := conf.GRPC.MaxRecvMsgSize
			if maxRecvMsgSize == 0 {
				maxRecvMsgSize = serverconfig.DefaultGRPCMaxRecvMsgSize
			}

			grpcAddress := fmt.Sprintf("127.0.0.1:%s", port)

			// If grpc is enabled, configure grpc rpcClient for grpc gateway and json-rpc.
			grpcClient, err := grpc.Dial(
				grpcAddress,
				grpc.WithTransportCredentials(insecure.NewCredentials()),
				grpc.WithDefaultCallOptions(
					grpc.ForceCodec(codec.NewProtoCodec(clientCtx.InterfaceRegistry).GRPCCodec()),
					grpc.MaxCallRecvMsgSize(maxRecvMsgSize),
					grpc.MaxCallSendMsgSize(maxSendMsgSize),
				),
			)
			if err != nil {
				return err
			}

			clientCtx = clientCtx.WithGRPCClient(grpcClient)
			ctx.Logger.Debug("gRPC rpcClient assigned to rpcClient context", "address", grpcAddress)
		}
	}

	var apiSrv *api.Server
	if conf.API.Enable {
		apiSrv = api.New(clientCtx, ctx.Logger.With("server", "api"))
		app.RegisterAPIRoutes(apiSrv, conf.API)

		if conf.Telemetry.Enabled {
			apiSrv.SetTelemetry(metrics)
		}

		if err := apiSrv.Listen(conf.Config); err != nil {
			return err
		}
		go func() { _ = apiSrv.Serve(conf.Config) }() // logs why it stopped

		defer apiSrv.Close()
	}

	var (
		grpcSrv    *grpc.Server
		grpcWebSrv *http.Server
	)

	if conf.GRPC.Enable {
		grpcSrv, err = servergrpc.StartGRPCServer(ctx.Logger, clientCtx, app, conf.GRPC, recorder)
		if err != nil {
			return err
		}
		defer grpcSrv.Stop()
		// The client dialed this port before it was bound and is backing off.
		if clientCtx.GRPCClient != nil {
			clientCtx.GRPCClient.ResetConnectBackoff()
		}
		if conf.GRPCWeb.Enable {
			grpcWebSrv, err = servergrpc.StartGRPCWeb(ctx.Logger, grpcSrv, conf.Config)
			if err != nil {
				ctx.Logger.Error("failed to start grpc-web http server", "error", err.Error())
				return err
			}

			defer func() {
				if err := grpcWebSrv.Close(); err != nil {
					logger.Error("failed to close the grpc-web http server", "error", err.Error())
				}
			}()
		}
	}

	var (
		httpSrv     *http.Server
		httpSrvDone chan struct{}
		wsSrv       jsonrpc.WebsocketsServer
	)

	if conf.JSONRPC.Enable {
		genDoc, err := genDocProvider()
		if err != nil {
			return err
		}

		clientCtx := clientCtx.WithChainID(genDoc.ChainID)

		tmEndpoint := "/websocket"
		tmRPCAddr := cfg.RPC.ListenAddress
		httpSrv, httpSrvDone, wsSrv, err = StartEthereumJSONRPC(
			ctx, clientCtx, tmRPCAddr, tmEndpoint, &conf, evmIdxer, recorder,
		)
		if err != nil {
			return err
		}
		defer func() {
			shutdownCtx, cancelFn := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancelFn()
			if err := wsSrv.Close(shutdownCtx); err != nil {
				logger.Error("WebSocket server shutdown", "err", err)
			}
			if err := httpSrv.Shutdown(shutdownCtx); err != nil {
				logger.Error("HTTP server shutdown produced a warning", "error", err.Error())
			} else {
				logger.Info("HTTP server shut down, waiting 5 sec")
				select {
				case <-time.Tick(5 * time.Second):
				case <-httpSrvDone:
				}
			}
		}()
	}

	// At this point it is safe to block the process if we're in query only mode as
	// we do not need to start Rosetta or handle any Tendermint related processes.
	if gRPCOnly {
		// wait for signal capture and gracefully return
		return sdkserver.WaitForQuitSignals()
	}

	var rosettaSrv crgserver.Server
	if conf.Rosetta.Enable {
		offlineMode := conf.Rosetta.Offline

		// If GRPC is not enabled rosetta cannot work in online mode, so it works in
		// offline mode.
		if !conf.GRPC.Enable {
			offlineMode = true
		}

		minGasPrices, err := sdk.ParseDecCoins(conf.MinGasPrices)
		if err != nil {
			ctx.Logger.Error("failed to parse minimum-gas-prices", "error", err.Error())
			return err
		}

		conf := &rosetta.Config{
			Blockchain:          conf.Rosetta.Blockchain,
			Network:             conf.Rosetta.Network,
			TendermintRPC:       ctx.Config.RPC.ListenAddress,
			GRPCEndpoint:        conf.GRPC.Address,
			Addr:                conf.Rosetta.Address,
			Retries:             conf.Rosetta.Retries,
			Offline:             offlineMode,
			GasToSuggest:        conf.Rosetta.GasToSuggest,
			EnableFeeSuggestion: conf.Rosetta.EnableFeeSuggestion,
			GasPrices:           minGasPrices.Sort(),
			Codec:               clientCtx.Codec.(*codec.ProtoCodec),
			InterfaceRegistry:   clientCtx.InterfaceRegistry,
		}

		rosettaSrv, err = rosetta.ServerFromConfig(conf)
		if err != nil {
			return err
		}

		errCh := make(chan error)
		go func() {
			if err := rosettaSrv.Start(); err != nil {
				errCh <- err
			}
		}()

		select {
		case err := <-errCh:
			return err
		case <-time.After(types.ServerStartTime): // assume server started successfully
		}
	}
	return waitForStop(switchDue)
}

// exitError is what the process exits with. After a signal that is 0.
func exitError(err error) error {
	if code, ok := err.(sdkserver.ErrorCode); ok && code.Code != flatshadow.SwitchExitCode {
		return nil
	}
	return err
}

// switchStopLimit is longer than an orderly stop takes: its servers and the flat
// copy have limits of their own, about 55 s in all.
const switchStopLimit = 2 * time.Minute

// stopForSwitch asks the start command to stop the node, and ends the process if
// it still runs after limit. Otherwise a node whose stop hangs would stay up
// without making blocks. The switch survives a kill at any point.
func stopForSwitch(switchDue chan<- struct{}, limit time.Duration, exit func(int), logger log.Logger) {
	close(switchDue)
	time.AfterFunc(limit, func() {
		logger.Error("the node did not stop for the switch in time; ending the process", "limit", limit.String())
		exit(flatshadow.SwitchExitCode)
	})
}

// orSwitch replaces an error of a node that has reached the switch height while
// it started. The handshake replays blocks, and it drops the type of the error
// with which the application refuses the switch height.
func orSwitch(switchDue <-chan struct{}, err error) error {
	select {
	case <-switchDue:
		return sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}
	default:
		return err
	}
}

// waitForStop waits for SIGINT, SIGTERM or the switch to the flat store, which
// is a clean stop with an exit code of its own.
func waitForStop(switchDue <-chan struct{}) sdkserver.ErrorCode {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	defer signal.Stop(sigs)
	select {
	case s := <-sigs:
		return sdkserver.ErrorCode{Code: int(s.(syscall.Signal)) + 128}
	case <-switchDue:
		return sdkserver.ErrorCode{Code: flatshadow.SwitchExitCode}
	}
}

// OpenIndexerDB opens the custom eth indexer db, using the same db backend as the main app
func OpenIndexerDB(rootDir string, backendType dbm.BackendType) (dbm.DB, error) {
	dataDir := filepath.Join(rootDir, "data")
	return dbm.NewDB("evmindexer", backendType, dataDir)
}

func OpenEVMIndexer(
	ctx *sdkserver.Context, indexerDb dbm.DB, clientCtx client.Context,
) (eth.EVMTxIndexer, *EVMTxIndexerService, error) {
	idxLogger := ctx.Logger.With("indexer", "evm")
	evmIndexer := indexer.NewEVMTxIndexer(indexerDb, idxLogger, clientCtx)

	evmIndexerService := NewEVMIndexerService(evmIndexer, clientCtx.Client.(cmtrpcclient.Client))
	evmIndexerService.SetLogger(idxLogger)

	errCh := make(chan error)
	go func() {
		if err := evmIndexerService.Start(); err != nil {
			errCh <- err
		}
	}()
	select {
	case err := <-errCh:
		return nil, nil, err
	case <-evmIndexerService.ready:
	}
	return evmIndexer, evmIndexerService, nil
}

func openTraceWriter(traceWriterFile string) (w io.Writer, err error) {
	if traceWriterFile == "" {
		return
	}

	filePath := filepath.Clean(traceWriterFile)
	return os.OpenFile(
		filePath,
		os.O_WRONLY|os.O_APPEND|os.O_CREATE,
		0o600,
	)
}

func warmWasmCache(app types.Application, home string) error {
	warmer, ok := app.(interface {
		WarmWasmCache(context.Context, string) error
	})
	if !ok {
		return nil
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return warmer.WarmWasmCache(ctx, home)
}

func startTelemetry(cfg config.Config) (*telemetry.Metrics, error) {
	if !cfg.Telemetry.Enabled {
		return nil, nil
	}
	return telemetry.New(cfg.Telemetry)
}

// WaitForQuitSignals waits for SIGINT and SIGTERM and returns.
func WaitForQuitSignals() sdkserver.ErrorCode {
	sigs := make(chan os.Signal, 1)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM)
	sig := <-sigs
	return sdkserver.ErrorCode{Code: int(sig.(syscall.Signal)) + 128}
}

// wrapCPUProfile runs callback in a goroutine, then wait for quit signals.
func wrapCPUProfile(ctx *sdkserver.Context, callback func() error) error {
	if cpuProfile := ctx.Viper.GetString(CPUProfile); cpuProfile != "" {
		f, err := os.Create(cpuProfile)
		if err != nil {
			return err
		}

		ctx.Logger.Info("starting CPU profiler", "profile", cpuProfile)
		if err := pprof.StartCPUProfile(f); err != nil {
			return err
		}

		defer func() {
			ctx.Logger.Info("stopping CPU profiler", "profile", cpuProfile)
			pprof.StopCPUProfile()
			if err := f.Close(); err != nil {
				ctx.Logger.Info("failed to close cpu-profile file", "profile", cpuProfile, "err", err.Error())
			}
		}()
	}

	errCh := make(chan error)
	go func() {
		errCh <- callback()
	}()

	select {
	case err := <-errCh:
		return err

	case <-time.After(types.ServerStartTime):
	}

	return WaitForQuitSignals()
}
