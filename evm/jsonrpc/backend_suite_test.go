package jsonrpc_test

import (
	"crypto/ecdsa"
	"math/big"
	"sync"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/ethereum/go-ethereum/params"
	"github.com/stretchr/testify/suite"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	bankcli "github.com/NibiruChain/nibiru/v2/x/bank/client/cli"

	"github.com/NibiruChain/nibiru/v2/evm/embeds"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm/jsonrpc"

	"github.com/NibiruChain/nibiru/v2/x/nutil"
	"github.com/NibiruChain/nibiru/v2/x/nutil/localnet"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"
)

func Test(t *testing.T) {
	suite.Run(t, new(Suite))
	suite.Run(t, new(BackendSuite))
	suite.Run(t, new(NodeSuite))
}

type BackendSuite struct {
	testutil.LogRoutingSuite

	cli localnet.CLI

	evmSenderPrivateKey *ecdsa.PrivateKey
	evmSenderEthAddr    gethcommon.Address
	evmSenderNibiAddr   sdk.AccAddress
	backend             *jsonrpc.Backend
	ethChainID          *big.Int
	SuccessfulTxs       map[string]SuccessfulTx
	accInfo             accInfoFixture
}

// testMutex is used to synchronize the tests which are broadcasting transactions concurrently
var testMutex sync.Mutex

var (
	recipient    = evmtest.NewEthPrivAcc().EthAddr
	amountToSend = evm.NativeToWei(big.NewInt(1))
)

type accInfoFixture struct {
	Recipient                     gethcommon.Address
	UnusedAddress                 gethcommon.Address
	RecipientBalanceBeforeBlock   rpc.BlockNumber
	ExpectedERC20InitialSupplyWei *big.Int
}

func (s *BackendSuite) SetupSuite() {
	s.T().Log("------------- SetupSuite: BEGIN ------------- ")
	s.LogRoutingSuite.SetupSuite()
	if err := nutil.EnsureLocalBlockchain(); err != nil {
		s.T().Skipf("localnet unavailable: %v", err)
	}

	localnetCLI, err := localnet.NewCLI()
	s.Require().NoError(err)
	s.cli = localnetCLI

	s.backend = localnetCLI.EthRpcBackend
	s.ethChainID = appconst.GetEthChainID(localnet.ChainID)
	s.SuccessfulTxs = make(map[string]SuccessfulTx)

	testAccPrivateKey, _ := crypto.GenerateKey()
	s.evmSenderPrivateKey = testAccPrivateKey
	s.evmSenderEthAddr = crypto.PubkeyToAddress(testAccPrivateKey.PublicKey)
	recipient = evmtest.NewEthPrivAcc().EthAddr
	s.T().Logf("SetupSuite: Funding `s.evmSenderEthAddr`: %s", s.evmSenderEthAddr.Hex())
	s.evmSenderNibiAddr = eth.EthAddrToNibiruAddr(s.evmSenderEthAddr)
	funds := sdk.NewCoins(sdk.NewInt64Coin(eth.EthBaseDenom, 100_000_000))

	txResp, err := s.cli.ExecTxCmd(
		bankcli.NewTxCmd(),
		[]string{"send", localnet.KeyName, s.evmSenderNibiAddr.String(), funds.String()},
	)
	s.Require().NoError(err)
	s.Require().NotEmpty(txResp.TxHash)
	s.T().Logf(
		"s.evmSenderEthAddr: %s, funds: %s, localnet validator: %s",
		s.evmSenderEthAddr, funds, s.cli.FromAddr,
	)

	// ExecTxCmd returned the delivered funding transaction. Its block
	// predates the transfer even if the localnet advances during setup.
	s.Require().Positive(txResp.Height)
	s.accInfo = accInfoFixture{
		Recipient:                     recipient,
		UnusedAddress:                 evmtest.NewEthPrivAcc().EthAddr,
		RecipientBalanceBeforeBlock:   rpc.NewBlockNumber(big.NewInt(txResp.Height)),
		ExpectedERC20InitialSupplyWei: erc20InitialSupplyWei(),
	}

	transfer, deploy, contract := s.transferAndDeploy(recipient)
	for _, pending := range []struct {
		name string
		hash gethcommon.Hash
	}{{"transfer", transfer}, {"deployContract", deploy}} {
		blockNumber, blockHash, receipt, err := WaitForReceipt(s, pending.hash)
		s.Require().NoError(err)
		s.Require().NotNil(blockNumber)
		s.Require().NotNil(blockHash)
		s.Require().NotNil(receipt)
		s.Require().Equal(pending.hash, receipt.TxHash)
		s.Require().Equal(gethcore.ReceiptStatusSuccessful, receipt.Status)
		blockNumberRpc := rpc.NewBlockNumber(blockNumber)
		s.SuccessfulTxs[pending.name] = SuccessfulTx{
			BlockNumber: blockNumber, BlockHash: blockHash,
			BlockNumberRpc: &blockNumberRpc, Receipt: receipt,
		}
	}
	s.Require().Equal(&contract, s.SuccessfulTxDeployContract().Receipt.ContractAddress)

	for txName, tx := range s.SuccessfulTxs {
		s.T().Logf(
			"SuccessfulTx(%s){ BlockNumber: %s, BlockHash: %s, TxHash: %s }",
			txName, tx.BlockNumber, tx.BlockHash.Hex(), tx.Receipt.TxHash.Hex(),
		)
	}
	s.T().Log("------------- SetupSuite: END   ------------- ")
}

func (s *BackendSuite) TearDownSuite() {
	s.Require().NoError(s.cli.Close())
}

func (s *BackendSuite) SuccessfulTxTransfer() SuccessfulTx {
	return s.SuccessfulTxs["transfer"]
}

func (s *BackendSuite) SuccessfulTxDeployContract() SuccessfulTx {
	return s.SuccessfulTxs["deployContract"]
}

func erc20InitialSupplyWei() *big.Int {
	initialSupply := big.NewInt(1_000_000)
	decimals := new(big.Int).Exp(big.NewInt(10), big.NewInt(18), nil)
	return new(big.Int).Mul(initialSupply, decimals)
}

type SuccessfulTx struct {
	BlockNumber    *big.Int
	BlockHash      *gethcommon.Hash
	Receipt        *jsonrpc.TransactionReceipt
	BlockNumberRpc *rpc.BlockNumber
}

// SendNibiViaEthTransfer sends nibi using the eth rpc backend
func (s *BackendSuite) SendNibiViaEthTransfer(
	to gethcommon.Address,
	amount *big.Int,
) gethcommon.Hash {
	return SendTransaction(s, transferTx(to, amount, s.getCurrentNonce(s.evmSenderEthAddr)))
}

func transferTx(to gethcommon.Address, amount *big.Int, nonce uint64) *gethcore.LegacyTx {
	return &gethcore.LegacyTx{To: &to, Nonce: nonce, Value: amount, Gas: params.TxGas, GasPrice: big.NewInt(1)}
}

// Only this suite signs with the sender, so reserve both nonces from one read.
func (s *BackendSuite) transferAndDeploy(to gethcommon.Address) (gethcommon.Hash, gethcommon.Hash, gethcommon.Address) {
	packedArgs, err := embeds.SmartContract_TestERC20.ABI.Pack("")
	s.Require().NoError(err)
	bytecodeForCall := append(embeds.SmartContract_TestERC20.Bytecode, packedArgs...)
	nonce := s.getCurrentNonce(s.evmSenderEthAddr)
	transfer := SendTransaction(s, transferTx(to, amountToSend, nonce))
	nonce++
	txHash := SendTransaction(
		s,
		&gethcore.LegacyTx{
			Nonce:    uint64(nonce),
			Data:     bytecodeForCall,
			Gas:      1_500_000,
			GasPrice: big.NewInt(1),
		},
	)
	contractAddr := crypto.CreateAddress(s.evmSenderEthAddr, nonce)
	return transfer, txHash, contractAddr
}

// SendTransaction signs and sends raw ethereum transaction
func SendTransaction(s *BackendSuite, tx *gethcore.LegacyTx) gethcommon.Hash {
	return s.broadcastRaw(s.signTx(tx))
}

func (s *BackendSuite) signTx(tx *gethcore.LegacyTx) []byte {
	signer := gethcore.LatestSignerForChainID(s.ethChainID)
	signedTx, err := gethcore.SignNewTx(s.evmSenderPrivateKey, signer, tx)
	s.Require().NoError(err)
	txBz, err := signedTx.MarshalBinary()
	s.Require().NoError(err)
	return txBz
}

func (s *BackendSuite) broadcastRaw(txBz []byte) gethcommon.Hash {
	txHash, err := s.cli.EvmRpc.Eth.SendRawTransaction(txBz)
	s.Require().NoError(err)
	return txHash
}

func waitForEthReceipt(api *jsonrpc.EthAPI, hash gethcommon.Hash) (*jsonrpc.TransactionReceipt, error) {
	return localnet.WaitForTxResult(hash.Hex(), func() (*jsonrpc.TransactionReceipt, error) {
		return api.GetTransactionReceipt(hash)
	})
}

func WaitForReceipt(s *BackendSuite, txHash gethcommon.Hash) (*big.Int, *gethcommon.Hash, *jsonrpc.TransactionReceipt, error) {
	receipt, err := waitForEthReceipt(s.cli.EvmRpc.Eth, txHash)
	if err != nil {
		return nil, nil, nil, err
	}
	return receipt.BlockNumber, &receipt.BlockHash, receipt, nil
}

// getUnibiBalance returns the balance of an address in unibi
func (s *BackendSuite) getUnibiBalance(address gethcommon.Address) *big.Int {
	latestBlock := rpc.EthLatestBlockNumber
	latestBlockOrHash := rpc.BlockNumberOrHash{BlockNumber: &latestBlock}
	balance, err := s.cli.EvmRpc.Eth.GetBalance(address, latestBlockOrHash)
	s.Require().NoError(err)
	return evm.WeiToNative(balance.ToInt())
}

// getCurrentNonce returns the current nonce of the funded account
func (s *BackendSuite) getCurrentNonce(address gethcommon.Address) uint64 {
	pendingBlock := rpc.EthPendingBlockNumber
	nonce, err := s.cli.EvmRpc.Eth.GetTransactionCount(address, rpc.BlockNumberOrHash{
		BlockNumber: &pendingBlock,
	})
	s.Require().NoError(err)

	return uint64(*nonce)
}

// broadcastSDKTx broadcasts the given SDK transaction and returns the response
func (s *BackendSuite) broadcastSDKTx(sdkTx sdk.Tx) *sdk.TxResponse {
	txBytes, err := s.backend.ClientCtx().TxConfig.TxEncoder()(sdkTx)
	s.Require().NoError(err)

	syncCtx := s.backend.ClientCtx().WithBroadcastMode(flags.BroadcastSync)
	rsp, err := syncCtx.BroadcastTx(txBytes)
	s.Require().NoError(err)
	return rsp
}

// buildContractCreationTx builds a contract creation transaction
func (s *BackendSuite) buildContractCreationTx(nonce uint64, gasLimit uint64) *gethcore.Transaction {
	packedArgs, err := embeds.SmartContract_TestERC20.ABI.Pack("")
	s.Require().NoError(err)
	bytecodeForCall := append(embeds.SmartContract_TestERC20.Bytecode, packedArgs...)

	creationTx := &gethcore.LegacyTx{
		Nonce:    nonce,
		Data:     bytecodeForCall,
		Gas:      gasLimit,
		GasPrice: big.NewInt(1),
	}

	signer := gethcore.LatestSignerForChainID(s.ethChainID)
	signedTx, err := gethcore.SignNewTx(s.evmSenderPrivateKey, signer, creationTx)
	s.Require().NoError(err)

	return signedTx
}

// buildContractCallTx builds a contract call transaction
func (s *BackendSuite) buildContractCallTx(
	contractAddr gethcommon.Address,
	nonce uint64,
	gasLimit uint64,
) *gethcore.Transaction {
	// recipient := crypto.CreateAddress(s.evmSenderEthAddr, 29381)
	transferAmount := big.NewInt(100)

	packedArgs, err := embeds.SmartContract_TestERC20.ABI.Pack(
		"transfer",
		recipient,
		transferAmount,
	)
	s.Require().NoError(err)

	transferTx := &gethcore.LegacyTx{
		Nonce:    nonce,
		Data:     packedArgs,
		Gas:      gasLimit,
		GasPrice: big.NewInt(1),
		To:       &contractAddr,
	}

	signer := gethcore.LatestSignerForChainID(s.ethChainID)
	signedTx, err := gethcore.SignNewTx(s.evmSenderPrivateKey, signer, transferTx)
	s.Require().NoError(err)

	return signedTx
}
