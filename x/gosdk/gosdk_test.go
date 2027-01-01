package gosdk_test

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/gosdk"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
	"github.com/NibiruChain/nibiru/v2/x/nutil/localnet"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testutil"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
)

// --------------------------------------------------
// NibiruClientSuite
// --------------------------------------------------

var (
	_ suite.SetupAllSuite    = (*Suite)(nil)
	_ suite.TearDownAllSuite = (*Suite)(nil)
)

type Suite struct {
	suite.Suite

	nibiruSdk    *gosdk.NibiruSDK
	grpcConn     *grpc.ClientConn
	localnetCLI  localnet.CLI
	localnetInfo gosdk.NetworkInfo
	accounts     []localnet.CLI
}

func TestGosdk(t *testing.T) {
	t.Parallel()
	suite.Run(t, new(Suite))
}

func (s *Suite) RPCEndpoint() string {
	return s.localnetInfo.TmRpcEndpoint
}

// SetupSuite implements the suite.SetupAllSuite interface. This function runs
// prior to all of the other tests in the suite.
func (s *Suite) SetupSuite() {
	if err := nutil.EnsureLocalBlockchain(); err != nil {
		s.T().Skipf("skipping localnet-backed Go SDK tests: %v", err)
	}

	s.localnetInfo = gosdk.NETWORK_INFO_DEFAULT

	localnetCLI, err := localnet.NewCLI()
	s.Require().NoError(err)
	s.localnetCLI = localnetCLI
	s.accounts, err = localnetCLI.NewAccounts(2, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000)))
	s.Require().NoError(err)

	grpcConn, err := gosdk.GetGRPCConnection(
		s.localnetInfo.GrpcEndpoint,
		true,
		5,
	)
	s.Require().NoError(err)
	s.Require().NotNil(grpcConn)
	s.grpcConn = grpcConn
}

func (s *Suite) ConnectGrpc() {
	grpcConn, err := gosdk.GetGRPCConnection(s.localnetInfo.GrpcEndpoint, true, 5)
	s.NoError(err)
	s.NotNil(grpcConn)
	s.grpcConn = grpcConn
}

func (s *Suite) TestNewNibiruSdk() {
	nibiruSdk, err := gosdk.NewNibiruSdk(
		s.localnetInfo.CmtChainID,
		s.grpcConn,
		s.RPCEndpoint(),
	)
	s.NoError(err)
	s.nibiruSdk = &nibiruSdk

	var hashes []string
	s.Run("DoTestBroadcastMsgs", func() { hashes = append(hashes, s.DoTestBroadcastMsgs(s.accounts[0])) })
	s.Run("DoTestBroadcastMsgsGrpc", func() { hashes = append(hashes, s.DoTestBroadcastMsgsGrpc(s.accounts[1])) })
	s.Require().Len(hashes, 2)
	_, err = s.localnetCLI.WaitForTxs(hashes...)
	s.Require().NoError(err)
	s.Run("DoTestNewQueryClient", func() {
		s.NotNil(s.nibiruSdk.Querier)
		s.NotNil(s.nibiruSdk.Querier.ClientConn)
	})
}

// FIXME: Q: What is the node home for a local validator?
func (s *Suite) UsefulPrints() {
	fmt.Printf("localnet grpc endpoint: %v\n", s.localnetInfo.GrpcEndpoint)
	fmt.Printf("localnet rpc endpoint: %v\n", s.localnetInfo.TmRpcEndpoint)
	fmt.Printf("localnet keyring dir: %v\n", s.localnetCLI.ClientCtx.KeyringDir)
}

func (s *Suite) AssertTxResponseSuccess(txResp *sdk.TxResponse) (txHashHex string) {
	s.NotNil(txResp)
	s.EqualValues(txResp.Code, 0)
	return txResp.TxHash
}

// msgSend returns a transfer from account and makes the SDK sign with its key.
func (s *Suite) msgSend(account localnet.CLI) sdk.Msg {
	s.nibiruSdk.Keyring = account.ClientCtx.Keyring
	amt := sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 420))
	return banktypes.NewMsgSend(account.FromAddr, testutil.NewAccAddress(), amt)
}

func (s *Suite) DoTestBroadcastMsgs(account localnet.CLI) (txHashHex string) {
	txResp, err := s.nibiruSdk.BroadcastMsgs(account.FromAddr, s.msgSend(account))
	s.NoError(err)
	return s.AssertTxResponseSuccess(txResp)
}

func (s *Suite) DoTestBroadcastMsgsGrpc(account localnet.CLI) (txHashHex string) {
	txResp, err := s.nibiruSdk.BroadcastMsgsGrpc(account.FromAddr, s.msgSend(account))
	s.NoError(err)
	txHashHex = s.AssertTxResponseSuccess(txResp)

	base := 10
	txRespCode := strconv.FormatUint(uint64(txResp.Code), base)
	s.EqualValuesf(txResp.Code, 0,
		"code: %v\nraw log: %s", txRespCode, txResp.RawLog)
	return txHashHex
}

func (s *Suite) TearDownSuite() {
	s.Require().NoError(s.localnetCLI.Close())
	if s.grpcConn != nil {
		s.Require().NoError(s.grpcConn.Close())
	}
	s.T().Log("leaving localnet state in place")
}

// TestGetGrpcConnection_NoNetwork waits for the whole dial timeout, so it runs
// beside the suite.
func TestGetGrpcConnection_NoNetwork(t *testing.T) {
	t.Parallel()
	grpcConn, err := gosdk.GetGRPCConnection(
		gosdk.NETWORK_INFO_DEFAULT.GrpcEndpoint+"notendpoint", true, 2,
	)
	require.Error(t, err)
	require.Nil(t, grpcConn)
}
