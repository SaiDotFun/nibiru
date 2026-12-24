package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/suite"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	"github.com/NibiruChain/nibiru/v2/x/nutil"
	"github.com/NibiruChain/nibiru/v2/x/nutil/localnet"
	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/cli"
	"github.com/NibiruChain/nibiru/v2/x/tokenfactory/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	rpcclientmock "github.com/NibiruChain/nibiru/v2/bft/rpc/client/mock"

	sdkclient "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/crypto/keyring"
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"
	sdktestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	sdktestutilcli "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/cli"
	testutilmod "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/module/testutil"
)

var (
	_ suite.SetupAllSuite    = (*TestSuite)(nil)
	_ suite.TearDownAllSuite = (*TestSuite)(nil)
)

type TestSuite struct {
	suite.Suite

	localnetCLI localnet.CLI
	admin       localnet.CLI // the validator hands it the denoms the tests use
}

const (
	localnetAdminChangeSubdenom = "adminchange"
)

func Test(t *testing.T) {
	suite.Run(t, new(CmdSuiteLite))
	suite.Run(t, new(TestSuite))
}

// TestTokenFactory: Runs the test suite with a deterministic order.
func (s *TestSuite) TestTokenFactory() {
	s.ensureTestDenoms()
	s.Run("CreateDenomTest", s.CreateDenomTest)
	s.Run("MintBurnTest", s.MintBurnTest)
	s.Run("ChangeAdminTest", s.ChangeAdminTest)
}

func (s *TestSuite) SetupSuite() {
	if err := nutil.EnsureLocalBlockchain(); err != nil {
		s.T().Skipf("skipping localnet-backed tokenfactory CLI tests: %v", err)
	}

	localnetCLI, err := localnet.NewCLI()
	s.Require().NoError(err)
	s.localnetCLI = localnetCLI

	accounts, err := localnetCLI.NewAccounts(1, sdk.NewCoins(sdk.NewInt64Coin(appconst.DENOM_UNIBI, 100_000_000)))
	s.Require().NoError(err)
	s.admin = accounts[0]
}

// ensureTestDenoms signs as the validator, because creating a denom takes the
// sudo root or a role that only the root can grant.
func (s *TestSuite) ensureTestDenoms() {
	subdenoms := []string{"nusd", "stnibi", "stnusd", localnetAdminChangeSubdenom}
	validator, admin := s.localnetCLI.FromAddr.String(), s.admin.FromAddr.String()
	var commands [][]string
	for _, subdenom := range subdenoms {
		commands = append(commands, []string{"create-denom", s.runSubdenom(subdenom)})
	}
	for _, subdenom := range []string{"nusd", localnetAdminChangeSubdenom} {
		commands = append(commands, []string{"change-admin", s.tokenfactoryDenom(subdenom), admin})
	}
	_, err := s.localnetCLI.ExecTxBatch(cli.NewTxCmd, commands...)
	s.Require().NoError(err)

	denoms := s.queryValidatorDenoms()
	for _, subdenom := range subdenoms {
		s.Require().Contains(denoms, s.tokenfactoryDenom(subdenom))
	}
	s.Require().Equal(validator, s.queryDenomInfo(s.tokenfactoryDenom("stnibi")).Admin)
}

func (s *TestSuite) CreateDenomTest() {
	s.T().Log("duplicate create-denom should fail once the denom exists")
	_, err := s.localnetCLI.ExecTxCmd(cli.NewTxCmd(), []string{"create-denom", s.runSubdenom("nusd")})
	s.Require().ErrorContains(err, "already registered")
}

func (s *TestSuite) MintBurnTest() {
	admin := s.admin.FromAddr.String()
	denom := s.tokenfactoryDenom("nusd")
	s.Require().Equal(admin, s.queryDenomInfo(denom).Admin)

	mint := func(name, coin, mintTo string, wantErr bool) tokenfactoryTx {
		return tokenfactoryTx{name: name, args: []string{"mint", coin, "--mint-to=" + mintTo}, wantErr: wantErr}
	}
	burn := func(name, coin, burnFrom string, wantErr bool) tokenfactoryTx {
		return tokenfactoryTx{name: name, args: []string{"burn", coin, "--burn-from=" + burnFrom}, wantErr: wantErr}
	}
	coin := "420" + denom
	s.execLocalTxs(
		mint("mint successfully", coin, admin, false),
		mint("mint unregistered denom", "420notadenom", admin, true),
		burn("burn unregistered denom", "420notadenom", admin, true),
		mint("mint invalid coin", "notacoin_231,,", admin, true),
		burn("burn invalid coin", "notacoin_231,,", admin, true),
		mint(`unable to parse "mint-to"`, coin, "invalidAddr", true),
		burn(`unable to parse "burn-from"`, coin, "invalidAddr", true),
		burn("burn successfully", coin, admin, false),
	)
}

func (s *TestSuite) ChangeAdminTest() {
	denom := s.tokenfactoryDenom(localnetAdminChangeSubdenom)
	newAdmin := "nibi1cr6tg4cjvux00pj6zjqkh6d0jzg7mksaywxyl3"

	s.Require().Equal(s.admin.FromAddr.String(), s.queryDenomInfo(denom).Admin)
	s.execLocalTxs(tokenfactoryTx{name: "change admin", args: []string{"change-admin", denom, newAdmin}})
	s.Require().Equal(newAdmin, s.queryDenomInfo(denom).Admin)
}

func (s *TestSuite) TestQueryModuleParams() {
	resp := new(types.QueryParamsResponse)
	s.Require().NoError(s.execLocalQuery(resp, "params"))
	s.Positive(resp.Params.DenomCreationGasConsume)
}

func (s *TestSuite) TearDownSuite() {
	s.Require().NoError(s.localnetCLI.Close())
	s.T().Log("leaving localnet state in place")
}

// runSubdenom keeps a second run on the same localnet from reusing a denom.
func (s *TestSuite) runSubdenom(subdenom string) string {
	addr := s.admin.FromAddr.String()
	return subdenom + "-" + addr[len(addr)-8:]
}

func (s *TestSuite) tokenfactoryDenom(subdenom string) string {
	return types.TFDenom{
		Creator:  s.localnetCLI.FromAddr.String(),
		Subdenom: s.runSubdenom(subdenom),
	}.Denom().String()
}

func (s *TestSuite) queryValidatorDenoms() []string {
	resp := new(types.QueryDenomsResponse)
	s.Require().NoError(s.execLocalQuery(resp, "denoms", s.localnetCLI.FromAddr.String()))
	return resp.Denoms
}

func (s *TestSuite) queryDenomInfo(denom string) *types.QueryDenomInfoResponse {
	resp := new(types.QueryDenomInfoResponse)
	s.Require().NoError(s.execLocalQuery(resp, "denom-info", denom))
	return resp
}

func (s *TestSuite) execLocalQuery(
	result codec.ProtoMarshaler,
	args ...string,
) error {
	cmd := cli.NewQueryCmd()
	s.T().Log(s.localnetCLI.RenderQueryCmd(cmd, args))
	return s.localnetCLI.ExecQueryCmd(cmd, args, result)
}

type tokenfactoryTx struct {
	name    string
	args    []string
	wantErr bool
}

// execLocalTxs broadcasts txs in order from the admin, then checks every
// outcome. A wanted error may come from the command, CheckTx or delivery.
func (s *TestSuite) execLocalTxs(txs ...tokenfactoryTx) {
	hashes := make([]string, len(txs))
	for i, tx := range txs {
		cmd := cli.NewTxCmd()
		s.T().Log(s.admin.RenderTxCmd(cmd, tx.args))
		hash, err := s.admin.Broadcast(cmd, tx.args)
		if !tx.wantErr {
			s.Require().NoError(err, tx.name)
		}
		hashes[i] = hash
	}
	for i, tx := range txs {
		if hashes[i] == "" {
			continue
		}
		delivered, err := s.admin.WaitForTx(hashes[i])
		s.Require().NoError(err, tx.name)
		s.Require().Equalf(tx.wantErr, delivered.Code != 0, "%s: code %d: %s", tx.name, delivered.Code, delivered.RawLog)
	}
}

type CmdTestCase struct {
	name      string
	args      []string
	extraArgs []string
	wantErr   string
}

// Flags for broadcasting transactions
func (s *CmdSuiteLite) commonTxArgs() []string {
	return []string{
		"--yes=true", // skip confirmation
		"--broadcast-mode=sync",
		"--fees=1unibi",
		"--chain-id=test-chain",
	}
}

type CmdSuiteLite struct {
	suite.Suite

	keyring    keyring.Keyring
	testEncCfg testutilmod.TestEncodingConfig

	testAcc sdktestutil.TestAccount
}

func (s *CmdSuiteLite) SetupSuite() {
	s.testEncCfg = testutilmod.TestEncodingConfig(app.MakeEncodingConfig())
	s.keyring = keyring.NewInMemory(s.testEncCfg.Codec)

	testAccs := sdktestutil.CreateKeyringAccounts(s.T(), s.keyring, 1)
	s.testAcc = testAccs[0]
}

func (s *CmdSuiteLite) TestCmdSetDenomMetadata() {
	s.T().Log(`Create a valid metadata file as "metadata.json"`)
	tempDir := s.T().TempDir()
	metadataFile, err := os.CreateTemp(tempDir, "metadata.json")
	s.Require().NoError(err)
	defer metadataFile.Close()

	_, err = metadataFile.Write([]byte(`
{
  "description": "A short description of the token",
  "denom_units": [
    {
      "denom": "testdenom"
    },
    {
      "denom": "TEST",
      "exponent": 6
    }
  ],
  "base": "testdenom",
  "display": "TEST",
  "name": "Test Token",
  "symbol": "TEST"
}`),
	)
	s.Require().NoError(err)

	metadatFilePath := metadataFile.Name()

	testCases := []CmdTestCase{
		{
			name: "happy: set-denom-metadata",
			args: []string{
				"set-denom-metadata",
				metadatFilePath,
			},
			extraArgs: []string{fmt.Sprintf("--from=%s", s.testAcc.Address)},
			wantErr:   "",
		},
		{
			name: "happy: sudo-set-denom-metadata",
			args: []string{
				"sudo-set-denom-metadata",
				metadatFilePath,
			},
			extraArgs: []string{fmt.Sprintf("--from=%s", s.testAcc.Address)},
			wantErr:   "",
		},
		{
			name: "happy: template flag",
			args: []string{
				"set-denom-metadata",
				"args.json",
				"--template",
			},
			extraArgs: []string{},
			wantErr:   "",
		},
		{
			name: "happy: template flag sudo",
			args: []string{
				"sudo-set-denom-metadata",
				"args.json",
				"--template",
			},
			extraArgs: []string{},
			wantErr:   "",
		},
		{
			name: "sad: no FILE given",
			args: []string{
				"set-denom-metadata",
			},
			extraArgs: []string{fmt.Sprintf("--from=%s", s.testAcc.Address)},
			wantErr:   "accepts 1 arg(s), received 0",
		},
		{
			name: "sad: file does not exist",
			args: []string{
				"set-denom-metadata",
				"not-a-file.json",
			},
			extraArgs: []string{fmt.Sprintf("--from=%s", s.testAcc.Address)},
			wantErr:   "no such file or directory",
		},
	}

	for _, tc := range testCases {
		testOutput := new(bytes.Buffer)
		tc.RunTxCmd(
			s,
			cli.NewTxCmd(),
			testOutput,
		)
	}
}

func (tc CmdTestCase) NewCtx(s *CmdSuiteLite) sdkclient.Context {
	return sdkclient.Context{}.
		WithKeyring(s.keyring).
		WithTxConfig(s.testEncCfg.TxConfig).
		WithCodec(s.testEncCfg.Codec).
		WithClient(sdktestutilcli.MockTendermintRPC{Client: rpcclientmock.Client{}}).
		WithAccountRetriever(sdkclient.MockAccountRetriever{}).
		WithOutput(io.Discard).
		WithChainID("test-chain")
}

func (tc CmdTestCase) RunTxCmd(s *CmdSuiteLite, txCmd *cobra.Command, output io.Writer) {
	s.Run(tc.name, func() {
		ctx := svrcmd.CreateExecuteContext(context.Background())

		cmd := txCmd
		cmd.SetContext(ctx)
		cmd.SetOutput(output)
		args := append(tc.args, s.commonTxArgs()...)
		cmd.SetArgs(append(args, tc.extraArgs...))

		s.Require().NoError(sdkclient.SetCmdClientContextHandler(tc.NewCtx(s), cmd))

		err := cmd.Execute()
		if tc.wantErr != "" {
			s.Require().ErrorContains(err, tc.wantErr)
			return
		}
		s.Require().NoError(err)
	})
}

func (tc CmdTestCase) RunQueryCmd(s *CmdSuiteLite, queryCmd *cobra.Command, output io.Writer) {
	s.Run(tc.name, func() {
		ctx := svrcmd.CreateExecuteContext(context.Background())

		cmd := queryCmd
		cmd.SetContext(ctx)
		cmd.SetOutput(output)
		args := tc.args // don't append common tx args
		cmd.SetArgs(append(args, tc.extraArgs...))

		s.Require().NoError(sdkclient.SetCmdClientContextHandler(tc.NewCtx(s), cmd))

		err := cmd.Execute()
		if tc.wantErr != "" {
			s.Require().ErrorContains(err, tc.wantErr)
			return
		}
		s.Require().NoError(err)
	})
}
