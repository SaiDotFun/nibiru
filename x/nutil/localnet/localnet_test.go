package localnet_test

import (
	"bytes"
	"context"
	"math/big"
	"sync"
	"testing"

	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/evm"
	nibidcmd "github.com/NibiruChain/nibiru/v2/x/cli/impl"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
	"github.com/NibiruChain/nibiru/v2/x/nutil/localnet"
)

func Test(t *testing.T) {
	suite.Run(t, new(Suite))
}

type Suite struct {
	suite.Suite

	localnetCLI localnet.CLI
}

var (
	_ suite.SetupAllSuite    = (*Suite)(nil)
	_ suite.TearDownAllSuite = (*Suite)(nil)
)

func (s *Suite) SetupSuite() {
	if err := nutil.EnsureLocalBlockchain(); err != nil {
		s.T().Skipf("skipping localnet tests since the chain isn't active: %v", err)
	}

	localnetCLI, err := localnet.NewCLI()
	s.Require().NoError(err)
	s.localnetCLI = localnetCLI
}

func (s *Suite) TearDownSuite() {
	s.Require().NoError(s.localnetCLI.Close())
}

func (s *Suite) TestLocalnetCLIRenderQueryCmd() {
	localnetCLI := localnet.CLI{
		FromName: localnet.KeyName,
		FromAddr: nutil.LocalnetValAddr,
		NodeURI:  localnet.NodeURI,
		TxFee:    localnet.TxFeeDefault,
		TxGas:    localnet.TxGasDefault,
	}

	cmd := &cobra.Command{Use: "tokenfactory"}
	got := localnetCLI.RenderQueryCmd(cmd, []string{"denom-info", "factory/nibi1abc/sub denom"})

	s.Require().Equal(
		"nibid q tokenfactory denom-info 'factory/nibi1abc/sub denom' --output=json --node=http://localhost:26657",
		got,
	)
}

func (s *Suite) TestLocalnetCLIRenderTxCmd() {
	localnetCLI := localnet.CLI{
		FromName: localnet.KeyName,
		FromAddr: nutil.LocalnetValAddr,
		NodeURI:  localnet.NodeURI,
		TxFee:    localnet.TxFeeDefault,
		TxGas:    localnet.TxGasDefault,
	}

	cmd := &cobra.Command{Use: "tokenfactory"}
	got := localnetCLI.RenderTxCmd(cmd, []string{"create-denom", "sub denom"})

	s.Require().Equal(
		"nibid tx tokenfactory create-denom 'sub denom' --from=validator --fees=1000unibi --gas=5000000 --yes=true --broadcast-mode=sync --chain-id=nibiru-localnet-0 --keyring-backend=test --node=http://localhost:26657 --output=json",
		got,
	)
}

func (s *Suite) TestLocalnetCLIRenderTxCmdWithOptions() {
	localnetCLI := localnet.CLI{
		FromName: localnet.KeyName,
		FromAddr: nutil.LocalnetValAddr,
		NodeURI:  localnet.NodeURI,
		TxFee:    localnet.TxFeeDefault,
		TxGas:    localnet.TxGasDefault,
	}

	cmd := &cobra.Command{Use: "wasm"}
	got := localnetCLI.RenderTxCmd(
		cmd,
		[]string{"store", "contract.wasm"},
		localnet.WithTxGas("auto"),
		localnet.WithTxGasAdjustment("1.5"),
		localnet.WithTxFees("10000000unibi"),
	)

	s.Require().Equal(
		"nibid tx wasm store contract.wasm --from=validator --fees=10000000unibi --gas=auto --yes=true --broadcast-mode=sync --chain-id=nibiru-localnet-0 --keyring-backend=test --node=http://localhost:26657 --output=json --gas-adjustment=1.5",
		got,
	)
}

func (s *Suite) TestNewCLIExposesTypedEvmRpcAPIs() {
	cli := s.localnetCLI
	s.Require().NotNil(cli.EvmRpc.Eth)
	s.Require().NotNil(cli.EvmRpc.Filters)
	s.Require().NotNil(cli.EvmRpc.Net)
	s.Require().NotNil(cli.EvmRpc.Debug)
}

func (s *Suite) TestLocalnetCLIQueryTxAndWaitHappyPath() {
	cli := s.localnetCLI

	var balances banktypes.QueryAllBalancesResponse
	s.Require().NoError(cli.ExecQueryCmd(
		nibidcmd.QueryCmd(),
		[]string{"bank", "balances", nutil.LocalnetValAddr.String()},
		&balances,
	))
	s.Require().True(
		balances.Balances.AmountOf(appconst.DENOM_UNIBI).IsPositive(),
		"validator should have spendable localnet funds",
	)

	recipient := bytes.Repeat([]byte{0x42}, 20)
	txResp, err := cli.ExecTxCmd(
		nibidcmd.TxCmd(),
		[]string{"bank", "send", localnet.KeyName, sdk.AccAddress(recipient).String(), "1" + appconst.DENOM_UNIBI},
	)
	s.Require().NoError(err)
	s.Require().NotEmpty(txResp.TxHash)

	nextHeight, err := cli.WaitForNextBlockVerbose()
	s.Require().NoError(err)
	s.Require().Positive(nextHeight)

	queriedTx, err := cli.QueryTx(txResp.TxHash)
	s.Require().NoError(err)
	s.Require().Equal(txResp.TxHash, queriedTx.TxHash)
}

func (s *Suite) TestAccounts() {
	coins := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000_000))
	accounts, err := s.localnetCLI.NewAccounts(4, coins)
	s.Require().NoError(err)
	recipient := sdk.AccAddress(accounts[0].Account.EthAddr.Bytes()).String()
	send := banktypes.NewMsgSend(nil, accounts[0].FromAddr, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1)))
	sendFrom := func(cli localnet.CLI) *cobra.Command {
		msg := *send
		msg.FromAddress = cli.FromAddr.String()
		return localnet.NewMsgTxCmd(&msg)
	}

	s.Run("concurrent pending transactions from each account", func() {
		// Hold the validator lock to show that accounts do not need it.
		lock, err := s.localnetCLI.LockValidator()
		s.Require().NoError(err)
		defer func() { s.Require().NoError(lock.Unlock()) }()
		var (
			wg     sync.WaitGroup
			mu     sync.Mutex
			hashes []string
		)
		for _, account := range accounts {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for i := 0; i < 5; i++ {
					hash, err := account.Broadcast(sendFrom(account), nil)
					if !s.NoError(err) {
						return
					}
					mu.Lock()
					hashes = append(hashes, hash)
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		s.Require().Len(hashes, 20)
		results, err := s.localnetCLI.WaitForTxs(hashes...)
		s.Require().NoError(err)
		s.Require().Len(results, 20)
		for _, account := range accounts {
			_, sequence, err := account.ClientCtx.AccountRetriever.GetAccountNumberSequence(account.ClientCtx, account.FromAddr)
			s.Require().NoError(err)
			s.Require().EqualValues(5, sequence)
		}
	})

	s.Run("batch, then estimated gas", func() {
		cli := accounts[1]
		args := []string{"bank", "send", cli.FromName, recipient, "1" + appconst.DENOM_UNIBI}
		results, err := cli.ExecTxBatch(nibidcmd.TxCmd, args, args)
		s.Require().NoError(err)
		s.Require().Len(results, 2)
		_, err = cli.ExecTxCmd(nibidcmd.TxCmd(), args, localnet.WithTxGas("auto"), localnet.WithTxGasAdjustment("1.5"))
		s.Require().NoError(err)
	})

	sendEvm := func(cli localnet.CLI) {
		ctx := context.Background()
		nonce, err := cli.EvmRpcClient.PendingNonceAt(ctx, cli.Account.EthAddr)
		s.Require().NoError(err)
		chainID, err := cli.EvmRpcClient.ChainID(ctx)
		s.Require().NoError(err)
		key, err := cli.Account.PrivKey.ToECDSA()
		s.Require().NoError(err)
		ethTx, err := gethcore.SignNewTx(key, gethcore.LatestSignerForChainID(chainID), &gethcore.LegacyTx{
			Nonce: nonce, To: &accounts[3].Account.EthAddr, Value: evm.NativeToWei(big.NewInt(1)),
			Gas: 21_000, GasPrice: evm.NativeToWei(big.NewInt(1)),
		})
		s.Require().NoError(err)
		s.Require().NoError(cli.EvmRpcClient.SendTransaction(ctx, ethTx))
		_, err = localnet.WaitForTxResult(ethTx.Hash().Hex(), func() (*gethcore.Receipt, error) {
			return cli.EvmRpcClient.TransactionReceipt(ctx, ethTx.Hash())
		})
		s.Require().NoError(err)
	}
	s.Run("EVM transaction moves the sequence", func() {
		cli := accounts[2]
		sendEvm(cli)
		_, err := cli.ExecTxCmd(sendFrom(cli), nil)
		s.Require().NoError(err)
		sendEvm(cli)
		_, err = cli.ExecTxCmd(sendFrom(cli), nil, localnet.WithTxGas("auto"), localnet.WithTxGasAdjustment("1.5"))
		s.Require().NoError(err)
	})
}
