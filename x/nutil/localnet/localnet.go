package localnet

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/gofrs/flock"
	"github.com/spf13/cobra"

	"github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtcli "github.com/NibiruChain/nibiru/v2/bft/libs/cli"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keyring"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	clitestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/cli"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authcli "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/client/cli"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	cryptocodec "github.com/NibiruChain/nibiru/v2/eth/crypto/codec"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/jsonrpc"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
)

const (
	ChainID        = "nibiru-localnet-0"
	KeyName        = "validator"
	NodeURI        = "http://localhost:26657"
	NodeWSURI      = "tcp://localhost:26657"
	NodeWSEndpoint = "/websocket"
	LocalnetEVMURI = "http://127.0.0.1:8545"
	TxFeeDefault   = "1000" + appconst.DENOM_UNIBI
	TxGasDefault   = "5000000"

	localnetPollInterval = 10 * time.Millisecond
)

type CLI struct {
	ClientCtx     client.Context
	FromName      string
	FromAddr      sdk.AccAddress
	NodeURI       string
	TxFee         string
	TxGas         string
	EthRpcBackend *jsonrpc.Backend

	EvmRpcClient *ethclient.Client
	EvmRpc       EvmRpcAPI

	// Account holds the key of a CLI from [CLI.NewAccounts]. It is zero when
	// the shared validator signs.
	Account evmtest.EthPrivKeyAcc
	signer  *signer

	tmWSClient *rpcclient.WSClient
	closeState *cliCloseState
}

type cliCloseState struct {
	once sync.Once
	err  error
}

type EvmRpcAPI struct {
	Eth     *jsonrpc.EthAPI
	Net     *jsonrpc.NetAPI
	Debug   *jsonrpc.DebugAPI
	Filters *jsonrpc.FiltersAPI
}

type TxOption func(*txOptions)

type txOptions struct {
	fromName      string
	txFee         string
	txGas         string
	gasAdjustment string
}

func WithTxFees(fees string) TxOption {
	return func(opts *txOptions) {
		opts.txFee = fees
	}
}

func WithTxGas(gas string) TxOption {
	return func(opts *txOptions) {
		opts.txGas = gas
	}
}

func WithTxGasAdjustment(gasAdjustment string) TxOption {
	return func(opts *txOptions) {
		opts.gasAdjustment = gasAdjustment
	}
}

func NewCLI() (out CLI, err error) {
	clientCtx, err := newClientCtx()
	if err != nil {
		return CLI{}, err
	}

	var (
		evmRpcClient *ethclient.Client
		tmWSClient   *rpcclient.WSClient
	)
	defer func() {
		if err != nil {
			if evmRpcClient != nil {
				evmRpcClient.Close()
			}
			if tmWSClient != nil && tmWSClient.IsRunning() {
				_ = tmWSClient.Stop()
			}
		}
	}()

	evmRpcClient, err = ethclient.Dial(LocalnetEVMURI)
	if err != nil {
		return CLI{}, fmt.Errorf("connect localnet EVM RPC client: %w", err)
	}

	tmWSClient, err = rpcclient.NewWS(NodeWSURI, NodeWSEndpoint)
	if err != nil {
		return CLI{}, fmt.Errorf("create localnet Tendermint websocket client: %w", err)
	}
	if err := tmWSClient.OnStart(); err != nil {
		return CLI{}, fmt.Errorf("start localnet Tendermint websocket client: %w", err)
	}

	serverCtx := server.NewDefaultContext()
	serverCtx.Logger = cmtlog.NewNopLogger()

	backend := jsonrpc.NewBackend(serverCtx, serverCtx.Logger, clientCtx, false, nil)
	apis := jsonrpc.GetRPCAPIs(
		serverCtx,
		clientCtx,
		tmWSClient,
		false,
		nil,
		[]string{
			jsonrpc.NamespaceEth,
			jsonrpc.NamespaceNet,
			jsonrpc.NamespaceDebug,
			jsonrpc.NamespaceWeb3,
			jsonrpc.NamespaceTxPool,
		},
	)
	evmRpcAPI, err := buildEvmRpcAPI(apis)
	if err != nil {
		return CLI{}, err
	}

	return CLI{
		ClientCtx:     clientCtx,
		FromName:      KeyName,
		FromAddr:      nutil.LocalnetValAddr,
		NodeURI:       NodeURI,
		TxFee:         TxFeeDefault,
		TxGas:         TxGasDefault,
		EthRpcBackend: backend,
		EvmRpcClient:  evmRpcClient,
		EvmRpc:        evmRpcAPI,
		tmWSClient:    tmWSClient,
		closeState:    new(cliCloseState),
	}, nil
}

func (c *CLI) Close() error {
	if c.closeState == nil {
		return nil
	}
	c.closeState.once.Do(func() {
		if c.EvmRpcClient != nil {
			c.EvmRpcClient.Close()
		}
		if c.tmWSClient != nil && c.tmWSClient.IsRunning() {
			c.closeState.err = c.tmWSClient.Stop()
		}
	})
	return c.closeState.err
}

func buildEvmRpcAPI(apis []gethrpc.API) (EvmRpcAPI, error) {
	var out EvmRpcAPI

	for _, api := range apis {
		switch svc := api.Service.(type) {
		case *jsonrpc.EthAPI:
			out.Eth = svc
		case *jsonrpc.FiltersAPI:
			out.Filters = svc
		case *jsonrpc.NetAPI:
			out.Net = svc
		case *jsonrpc.DebugAPI:
			out.Debug = svc
		}
	}

	if out.Eth == nil {
		return EvmRpcAPI{}, errors.New("localnet RPC APIs missing eth service")
	}
	if out.Filters == nil {
		return EvmRpcAPI{}, errors.New("localnet RPC APIs missing filters service")
	}
	if out.Net == nil {
		return EvmRpcAPI{}, errors.New("localnet RPC APIs missing net service")
	}
	if out.Debug == nil {
		return EvmRpcAPI{}, errors.New("localnet RPC APIs missing debug service")
	}

	return out, nil
}

func newClientCtx() (client.Context, error) {
	encCfg := app.MakeEncodingConfig()
	// The keyring of an account and its delivered transactions hold eth keys.
	cryptocodec.RegisterInterfaces(encCfg.InterfaceRegistry)

	nodeHome := os.Getenv("NIBIRU_LOCALNET_HOME")
	if nodeHome == "" {
		nodeHome = app.DefaultNodeHome
	}

	kb, err := keyring.New(
		sdk.KeyringServiceName(),
		keyring.BackendTest,
		nodeHome,
		os.Stdin,
		encCfg.Codec,
	)
	if err != nil {
		return client.Context{}, fmt.Errorf("create localnet keyring: %w", err)
	}

	rpcClient, err := client.NewClientFromNode(NodeURI)
	if err != nil {
		return client.Context{}, fmt.Errorf("connect localnet RPC client: %w", err)
	}

	return client.Context{}.
		WithCodec(encCfg.Codec).
		WithInterfaceRegistry(encCfg.InterfaceRegistry).
		WithTxConfig(encCfg.TxConfig).
		WithLegacyAmino(encCfg.Amino).
		WithInput(os.Stdin).
		WithAccountRetriever(authtypes.AccountRetriever{}).
		WithHomeDir(nodeHome).
		WithKeyringDir(nodeHome).
		WithKeyring(kb).
		WithFromName(KeyName).
		WithFromAddress(nutil.LocalnetValAddr).
		WithChainID(ChainID).
		WithNodeURI(NodeURI).
		WithClient(rpcClient).
		WithBroadcastMode(flags.BroadcastSync).
		WithOutput(io.Discard), nil
}

func (c CLI) ExecQueryCmd(
	cmd *cobra.Command,
	args []string,
	result codec.ProtoMarshaler,
) error {
	out, err := c.ExecQueryCmdBz(cmd, args)
	if err != nil {
		return err
	}
	return c.ClientCtx.Codec.UnmarshalJSON(out, result)
}

func (c CLI) ExecQueryCmdBz(cmd *cobra.Command, args []string) ([]byte, error) {
	renderedCmd := c.RenderQueryCmd(cmd, args)
	args = c.queryArgs(args)

	out, err := clitestutil.ExecTestCLICmd(c.ClientCtx, cmd, args)
	if err != nil {
		return nil, fmt.Errorf("failed to execute query %s: %w: %s", renderedCmd, err, out.String())
	}
	return append([]byte(nil), out.Bytes()...), nil
}

func (c CLI) QueryTx(txHash string) (*sdk.TxResponse, error) {
	var queryResp sdk.TxResponse
	if err := c.ExecQueryCmd(
		authcli.QueryTxCmd(),
		[]string{txHash},
		&queryResp,
	); err != nil {
		return nil, err
	}

	return &queryResp, nil
}

// LockValidator serializes transactions signed by the shared localnet validator
// across Go test processes. Hold the lock from account lookup through delivery.
func (c CLI) LockValidator() (*flock.Flock, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	lock := flock.New(filepath.Join(c.ClientCtx.HomeDir, ".localnet-validator.lock"))
	if _, err := lock.TryLockContext(ctx, 25*time.Millisecond); err != nil {
		return nil, fmt.Errorf("lock localnet validator: %w", err)
	}
	return lock, nil
}

func (c CLI) broadcastTx(cmd *cobra.Command, txArgs []string, renderedCmd string) (*sdk.TxResponse, error) {
	resetCmdContexts(cmd)
	out, err := clitestutil.ExecTestCLICmd(c.ClientCtx, cmd, txArgs)
	// Other signers' transactions change what each simulation measures, and
	// "--gas auto" gives up when the gas keeps rising. It has sent nothing yet.
	for retry := 0; retry < 2 && err != nil && strings.Contains(err.Error(), "gas estimate did not stabilize"); retry++ {
		resetCmdContexts(cmd)
		out, err = clitestutil.ExecTestCLICmd(c.ClientCtx, cmd, txArgs)
	}
	if err != nil {
		return nil, fmt.Errorf("failed to execute tx %s: %w: %s", renderedCmd, err, out.String())
	}

	txResp := new(sdk.TxResponse)
	if err := c.ClientCtx.Codec.UnmarshalJSON(out.Bytes(), txResp); err != nil {
		return nil, fmt.Errorf("failed to decode tx response for %s: %w: %s", renderedCmd, err, out.String())
	}

	return txResp, nil
}

func (c CLI) ExecTxCmd(
	cmd *cobra.Command,
	args []string,
	opts ...TxOption,
) (response *sdk.TxResponse, err error) {
	if c.signer != nil {
		hash, err := c.Broadcast(cmd, args, opts...)
		if err != nil {
			return nil, err
		}
		results, err := c.WaitForTxs(hash)
		if err != nil {
			return nil, fmt.Errorf("tx failed for %s: %w", c.RenderTxCmd(cmd, args, opts...), err)
		}
		return results[0], nil
	}

	lock, err := c.LockValidator()
	if err != nil {
		return nil, err
	}
	defer func() {
		if unlockErr := lock.Unlock(); unlockErr != nil {
			err = errors.Join(err, unlockErr)
		}
	}()

	renderedCmd := c.RenderTxCmd(cmd, args, opts...)
	txArgs := c.txArgs(args, opts...)

	for attempt := 0; attempt < 3; attempt++ {
		txResp, err := c.broadcastTx(cmd, txArgs, renderedCmd)
		if err != nil {
			return nil, err
		}

		failureCode := txResp.Code
		failureLog := txResp.RawLog
		if txResp.Code == types.CodeTypeOK {
			if txResp.TxHash == "" {
				return txResp, nil
			}

			deliveredResp, err := c.WaitForTx(txResp.TxHash)
			if err != nil {
				return nil, fmt.Errorf("failed waiting for tx %s (%s): %w", txResp.TxHash, renderedCmd, err)
			}
			if deliveredResp.Code == types.CodeTypeOK {
				return deliveredResp, nil
			}

			failureCode = deliveredResp.Code
			failureLog = deliveredResp.RawLog
		}

		expectedSeq, _, ok := nutil.ParseAccountSequenceMismatch(failureLog)
		if !ok || attempt == 2 {
			return nil, fmt.Errorf("tx failed for %s with code %d: %s", renderedCmd, failureCode, failureLog)
		}

		accountNumber, _, err := c.ClientCtx.AccountRetriever.GetAccountNumberSequence(c.ClientCtx, c.FromAddr)
		if err != nil {
			return nil, fmt.Errorf("failed to get account number for sequence retry of %s: %w", renderedCmd, err)
		}
		txArgs = setTxRetryFlags(
			txArgs,
			strconv.FormatUint(accountNumber, 10),
			strconv.FormatUint(expectedSeq, 10),
		)
		renderedCmd = renderNibidCmd("tx", cmd, txArgs)
	}

	return nil, fmt.Errorf("exhausted sequence retries for %s", renderedCmd)
}

func setTxRetryFlags(args []string, accountNumber string, sequence string) []string {
	out := setTxFlag(args, flags.FlagOffline, "true")
	out = setTxFlag(out, flags.FlagAccountNumber, accountNumber)
	return setTxFlag(out, flags.FlagSequence, sequence)
}

func setTxFlag(args []string, flagName string, flagValue string) []string {
	flagArg := fmt.Sprintf("--%s=%s", flagName, flagValue)
	out := append([]string(nil), args...)
	for i, arg := range out {
		if arg == fmt.Sprintf("--%s", flagName) && i+1 < len(out) {
			out[i+1] = flagValue
			return out
		}
		if strings.HasPrefix(arg, fmt.Sprintf("--%s=", flagName)) {
			out[i] = flagArg
			return out
		}
	}
	return append(out, flagArg)
}

func resetCmdContexts(cmd *cobra.Command) {
	// Clear stale contexts so subcommands inherit the real client context that
	// [clitestutil.ExecTestCLICmd] sets on the root command before execution.
	//
	// Cobra treats nil as "inherit parent context". Using [context.TODO] here
	// would block inheritance.
	cmd.SetContext(nil) //nolint:staticcheck
	for _, child := range cmd.Commands() {
		resetCmdContexts(child)
	}
}

func (c CLI) RenderQueryCmd(cmd *cobra.Command, args []string) string {
	return renderNibidCmd("q", cmd, c.queryArgs(args))
}

func (c CLI) RenderTxCmd(
	cmd *cobra.Command,
	args []string,
	opts ...TxOption,
) string {
	return renderNibidCmd("tx", cmd, c.txArgs(args, opts...))
}

func (c CLI) queryArgs(args []string) []string {
	argsCopy := append([]string(nil), args...)
	return append(argsCopy,
		fmt.Sprintf("--%s=%s", cmtcli.OutputFlag, "json"),
		fmt.Sprintf("--%s=%s", flags.FlagNode, c.NodeURI),
	)
}

func (c CLI) txArgs(args []string, opts ...TxOption) []string {
	txOpts := c.defaultTxOptions()
	for _, opt := range opts {
		opt(&txOpts)
	}

	argsCopy := append([]string(nil), args...)
	txArgs := append(argsCopy,
		fmt.Sprintf("--%s=%s", flags.FlagFrom, txOpts.fromName),
		fmt.Sprintf("--%s=%s", flags.FlagFees, txOpts.txFee),
		fmt.Sprintf("--%s=%s", flags.FlagGas, txOpts.txGas),
		fmt.Sprintf("--%s=true", flags.FlagSkipConfirmation),
		fmt.Sprintf("--%s=%s", flags.FlagBroadcastMode, flags.BroadcastSync),
		fmt.Sprintf("--%s=%s", flags.FlagChainID, ChainID),
	)
	if c.signer == nil {
		// Naming a backend would replace the in-memory keyring of an account.
		txArgs = append(txArgs, fmt.Sprintf("--%s=%s", flags.FlagKeyringBackend, keyring.BackendTest))
	}
	txArgs = append(txArgs,
		fmt.Sprintf("--%s=%s", flags.FlagNode, c.NodeURI),
		fmt.Sprintf("--%s=%s", cmtcli.OutputFlag, "json"),
	)
	if txOpts.gasAdjustment != "" {
		txArgs = append(txArgs, fmt.Sprintf("--%s=%s", flags.FlagGasAdjustment, txOpts.gasAdjustment))
	}
	return txArgs
}

func (c CLI) defaultTxOptions() txOptions {
	return txOptions{
		fromName: c.FromName,
		txFee:    c.TxFee,
		txGas:    c.TxGas,
	}
}

func renderNibidCmd(verb string, cmd *cobra.Command, args []string) string {
	parts := []string{"nibid"}
	if verb != "" {
		parts = append(parts, verb)
	}
	if shouldRenderCmdName(verb, cmd) {
		parts = append(parts, cmd.Name())
	}
	for _, arg := range args {
		parts = append(parts, quoteShellArg(arg))
	}
	return strings.Join(parts, " ")
}

func shouldRenderCmdName(verb string, cmd *cobra.Command) bool {
	cmdName := cmd.Name()
	if cmdName == verb {
		return false
	}
	if verb == "q" && cmdName == "query" {
		return false
	}
	return true
}

func quoteShellArg(arg string) string {
	if arg == "" {
		return "''"
	}

	if !strings.ContainsAny(arg, " \t\n'\"\\$`;&|<>()[]{}*?!#~") {
		return arg
	}

	return "'" + strings.ReplaceAll(arg, "'", `'\''`) + "'"
}

func (c CLI) WaitForTx(txHash string) (*sdk.TxResponse, error) {
	initialHeight, err := c.LatestHeight()
	if err != nil {
		return nil, fmt.Errorf("failed to read initial height for tx %s: %w", txHash, err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	txResp, err := waitForTxResult(ctx, txHash, func() (*sdk.TxResponse, error) { return c.QueryTx(txHash) })
	if err != nil {
		return nil, c.txInclusionDiagnostic(txHash, initialHeight, err)
	}
	return txResp, nil
}

// After a timeout, distinguish a late inclusion from a transaction that is
// still missing after ten more blocks.
func (c CLI) txInclusionDiagnostic(txHash string, initialHeight int64, originalErr error) error {
	failedHeight, err := c.LatestHeight()
	if err != nil {
		return fmt.Errorf("failed to query tx %s before the inclusion timeout (cannot read diagnostic height: %v): %w", txHash, err, originalErr)
	}
	currentHeight, waitErr := c.WaitForHeightWithTimeout(failedHeight+10, 30*time.Second)
	if currentHeight < failedHeight {
		currentHeight = failedHeight
	}
	poolSize := "unavailable"
	if mempool, ok := c.ClientCtx.Client.(cmtrpcclient.MempoolClient); ok {
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if result, err := mempool.NumUnconfirmedTxs(ctx); err == nil {
			poolSize = strconv.Itoa(result.Total)
		}
	}
	details := fmt.Sprintf("initial observed height %d, original failure height %d, current height %d, mempool size %s", initialHeight, failedHeight, currentHeight, poolSize)
	if waitErr != nil {
		details += fmt.Sprintf(", diagnostic wait: %v", waitErr)
	}
	txResp, queryErr := c.QueryTx(txHash)
	if queryErr == nil {
		return fmt.Errorf("failed to query tx %s before the inclusion timeout: included late at height %d, %d blocks after broadcast (%s, code %d): %w", txHash, txResp.Height, txResp.Height-initialHeight, details, txResp.Code, originalErr)
	}
	return fmt.Errorf("failed to query tx %s before the inclusion timeout: not included after %d blocks (%s): %w", txHash, currentHeight-initialHeight, details, queryErr)
}

// WaitForTxResult polls the index directly. A new block does not imply
// that its transactions are queryable yet. A failed delivery is still a
// result and the caller must check its code or receipt status.
func WaitForTxResult[T any](hash string, query func() (*T, error)) (*T, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return waitForTxResult(ctx, hash, query)
}

func waitForTxResult[T any](ctx context.Context, hash string, query func() (*T, error)) (*T, error) {
	ticker := time.NewTicker(localnetPollInterval)
	defer ticker.Stop()
	for {
		result, err := query()
		if err == nil && result != nil {
			return result, nil
		}
		select {
		case <-ticker.C:
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("waiting for tx %s: %w (last query: %w)", hash, ctx.Err(), err)
			}
			return nil, fmt.Errorf("waiting for tx %s: %w", hash, ctx.Err())
		}
	}
}

func (c CLI) LatestHeight() (int64, error) {
	if c.ClientCtx.Client == nil {
		return 0, errors.New("localnet client context has no RPC client")
	}

	status, err := c.ClientCtx.Client.Status(context.Background())
	if err != nil {
		return 0, err
	}
	return status.SyncInfo.LatestBlockHeight, nil
}

func (c CLI) WaitForHeight(h int64) (int64, error) {
	return c.WaitForHeightWithTimeout(h, 5*time.Minute)
}

func (c CLI) WaitForHeightWithTimeout(h int64, timeout time.Duration) (int64, error) {
	if c.ClientCtx.Client == nil {
		return 0, errors.New("localnet client context has no RPC client")
	}

	var latestHeight int64
	status, err := c.ClientCtx.Client.Status(context.Background())
	if err == nil && status != nil {
		latestHeight = status.SyncInfo.LatestBlockHeight
		if latestHeight >= h {
			return latestHeight, nil
		}
	}

	ticker := time.NewTicker(localnetPollInterval)
	defer ticker.Stop()

	timer := time.NewTimer(timeout)
	defer timer.Stop()

	for {
		select {
		case <-timer.C:
			return latestHeight, errors.New("timeout exceeded waiting for localnet block")
		case <-ticker.C:
			status, err := c.ClientCtx.Client.Status(context.Background())
			if err == nil && status != nil {
				latestHeight = status.SyncInfo.LatestBlockHeight
				if latestHeight >= h {
					return latestHeight, nil
				}
			}
		}
	}
}

func (c CLI) WaitForNextBlockVerbose() (int64, error) {
	lastBlock, err := c.LatestHeight()
	if err != nil {
		return -1, err
	}

	newBlock := lastBlock + 1
	_, err = c.WaitForHeight(newBlock)
	if err != nil {
		return lastBlock, err
	}

	return newBlock, nil
}

func (c CLI) WaitForNextBlock() error {
	_, err := c.WaitForNextBlockVerbose()
	return err
}
