package cli_test

import (
	"bytes"
	"context"
	"fmt"
	"io"

	"github.com/cosmos/gogoproto/proto"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmbytes "github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	svrcmd "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/cmd"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil"
	clitestutil "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/cli"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/query"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"

	"github.com/NibiruChain/nibiru/v2/x/nutil/flags"

	"github.com/NibiruChain/nibiru/v2/x/bank/client/cli"
)

func (s *CLITestSuite) TestGetBalancesCmd() {
	accounts := testutil.CreateKeyringAccounts(s.T(), s.kr, 1)

	cmd := cli.GetBalancesCmd()
	cmd.SetOutput(io.Discard)

	testCases := []struct {
		name         string
		ctxGen       func() client.Context
		args         []string
		expectResult proto.Message
		expectErr    bool
	}{
		{
			"valid query",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QueryAllBalancesResponse{})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&types.QueryAllBalancesResponse{},
			false,
		},
		{
			"valid query with denom",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QueryBalanceResponse{
					Balance: &sdk.Coin{},
				})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				fmt.Sprintf("--%s=photon", cli.FlagDenom),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&sdk.Coin{},
			false,
		},
		{
			"invalid Address",
			func() client.Context {
				return s.baseCtx
			},
			[]string{
				"foo",
			},
			nil,
			true,
		},
		{
			"invalid denom",
			func() client.Context {
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Code: 1,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				fmt.Sprintf("--%s=foo", cli.FlagDenom),
			},
			nil,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var outBuf bytes.Buffer

			clientCtx := tc.ctxGen().WithOutput(&outBuf)
			ctx := svrcmd.CreateExecuteContext(context.Background())

			cmd.SetContext(ctx)
			cmd.SetArgs(tc.args)

			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.expectErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(s.encCfg.Codec.UnmarshalJSON(outBuf.Bytes(), tc.expectResult))
				s.Require().NoError(err)
			}
		})
	}
}

func (s *CLITestSuite) TestGetBalanceCmd() {
	accounts := testutil.CreateKeyringAccounts(s.T(), s.kr, 1)

	cmd := cli.GetBalanceCmd()
	cmd.SetOutput(io.Discard)

	testCases := []struct {
		name         string
		ctxGen       func() client.Context
		args         []string
		expectResult proto.Message
		expectErr    bool
	}{
		{
			"valid query",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QueryBalanceResponse{
					Balance: &sdk.Coin{},
				})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				"photon",
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&sdk.Coin{},
			false,
		},
		{
			"invalid addr",
			func() client.Context {
				return s.baseCtx
			},
			[]string{
				"foo",
				"photon",
			},
			nil,
			true,
		},
		{
			"invalid denom",
			func() client.Context {
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Code: 1,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				"foo",
			},
			nil,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var outBuf bytes.Buffer

			clientCtx := tc.ctxGen().WithOutput(&outBuf)
			ctx := svrcmd.CreateExecuteContext(context.Background())

			cmd.SetContext(ctx)
			cmd.SetArgs(tc.args)

			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.expectErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(s.encCfg.Codec.UnmarshalJSON(outBuf.Bytes(), tc.expectResult))
				s.Require().NoError(err)
			}
		})
	}
}

func (s *CLITestSuite) TestGetSpendableBalancesCmd() {
	accounts := testutil.CreateKeyringAccounts(s.T(), s.kr, 1)

	cmd := cli.GetSpendableBalancesCmd()
	cmd.SetOutput(io.Discard)

	testCases := []struct {
		name         string
		ctxGen       func() client.Context
		args         []string
		expectResult proto.Message
		expectErr    bool
	}{
		{
			"valid query",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QuerySpendableBalancesResponse{})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&types.QuerySpendableBalancesResponse{},
			false,
		},
		{
			"valid query with denom flag",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QuerySpendableBalanceByDenomRequest{})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				accounts[0].Address.String(),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
				fmt.Sprintf("--%s=photon", cli.FlagDenom),
			},
			&types.QuerySpendableBalanceByDenomResponse{},
			false,
		},
		{
			"invalid Address",
			func() client.Context {
				return s.baseCtx
			},
			[]string{
				"foo",
			},
			nil,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var outBuf bytes.Buffer

			clientCtx := tc.ctxGen().WithOutput(&outBuf)
			ctx := svrcmd.CreateExecuteContext(context.Background())

			cmd.SetContext(ctx)
			cmd.SetArgs(tc.args)

			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.expectErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(s.encCfg.Codec.UnmarshalJSON(outBuf.Bytes(), tc.expectResult))
				s.Require().NoError(err)
			}
		})
	}
}

// queryRecorder keeps the last ABCI query that a command sent.
type queryRecorder struct {
	clitestutil.MockTendermintRPC
	path string
	data []byte
}

func (r *queryRecorder) ABCIQueryWithOptions(
	ctx context.Context,
	path string,
	data tmbytes.HexBytes,
	opts cmtrpcclient.ABCIQueryOptions,
) (*coretypes.ResultABCIQuery, error) {
	r.path, r.data = path, data
	return r.MockTendermintRPC.ABCIQueryWithOptions(ctx, path, data, opts)
}

func (s *CLITestSuite) TestDenomMetadataCmds() {
	const (
		denom      = "tf/creator/photon"
		singlePath = "/cosmos.bank.v1beta1.Query/DenomMetadata"
		listPath   = "/cosmos.bank.v1beta1.Query/DenomsMetadata"
	)

	testCases := []struct {
		name     string
		args     []string
		wantPath string
		wantReq  interface{ Marshal() ([]byte, error) }
		wantErr  string
	}{
		{
			name:     "one denom as an argument",
			args:     []string{"denom-metadata", denom},
			wantPath: singlePath,
			wantReq:  &types.QueryDenomMetadataRequest{Denom: denom},
		},
		{
			name:     "one denom as the deprecated flag",
			args:     []string{"denom-metadata", "--denom", denom},
			wantPath: singlePath,
			wantReq:  &types.QueryDenomMetadataRequest{Denom: denom},
		},
		{
			name:    "no denom does not list everything",
			args:    []string{"denom-metadata"},
			wantErr: "denoms-metadata",
		},
		{
			name:    "argument and flag together",
			args:    []string{"denom-metadata", denom, "--denom", denom},
			wantErr: "not both",
		},
		{
			name:     "list defaults to one page",
			args:     []string{"denoms-metadata"},
			wantPath: listPath,
			wantReq: &types.QueryDenomsMetadataRequest{
				Pagination: &query.PageRequest{Limit: 100},
			},
		},
		{
			name:     "list sends page flags",
			args:     []string{"denoms-metadata", "--limit=5", "--page=3", "--count-total"},
			wantPath: listPath,
			wantReq: &types.QueryDenomsMetadataRequest{
				Pagination: &query.PageRequest{Limit: 5, Offset: 10, CountTotal: true},
			},
		},
		{
			name:     "list accepts the page key as printed",
			args:     []string{"denoms-metadata", "--page-key=dW5pYmk="},
			wantPath: listPath,
			wantReq: &types.QueryDenomsMetadataRequest{
				Pagination: &query.PageRequest{Key: []byte("unibi"), Limit: 100},
			},
		},
		{
			name:    "list rejects a malformed page key",
			args:    []string{"denoms-metadata", "--page-key=%"},
			wantErr: "illegal base64",
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			rec := &queryRecorder{
				MockTendermintRPC: clitestutil.NewMockTendermintRPC(abci.ResponseQuery{}),
			}
			cmd := cli.GetQueryCmd()
			cmd.SetOut(io.Discard)
			cmd.SetErr(io.Discard)
			cmd.SetArgs(tc.args)
			cmd.SetContext(svrcmd.CreateExecuteContext(context.Background()))
			clientCtx := s.baseCtx.WithClient(rec).WithOutput(io.Discard)
			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.wantErr != "" {
				s.Require().ErrorContains(err, tc.wantErr)
				s.Require().Empty(rec.path)
				return
			}
			s.Require().NoError(err)
			s.Require().Equal(tc.wantPath, rec.path)
			want, err := tc.wantReq.Marshal()
			s.Require().NoError(err)
			s.Require().Equal(want, rec.data)
		})
	}
}

func (s *CLITestSuite) TestGetCmdQueryTotalSupply() {
	cmd := cli.GetCmdQueryTotalSupply()
	cmd.SetOutput(io.Discard)

	testCases := []struct {
		name         string
		ctxGen       func() client.Context
		args         []string
		expectResult proto.Message
		expectErr    bool
	}{
		{
			"valid query",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QueryTotalSupplyResponse{})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&types.QueryTotalSupplyResponse{},
			false,
		},
		{
			"valid query with denom",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QuerySupplyOfResponse{
					Amount: sdk.Coin{},
				})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				fmt.Sprintf("--%s=photon", cli.FlagDenom),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&sdk.Coin{},
			false,
		},
		{
			"invalid query with denom",
			func() client.Context {
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Code: 1,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				fmt.Sprintf("--%s=foo", cli.FlagDenom),
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			nil,
			true,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var outBuf bytes.Buffer

			clientCtx := tc.ctxGen().WithOutput(&outBuf)
			ctx := svrcmd.CreateExecuteContext(context.Background())

			cmd.SetContext(ctx)
			cmd.SetArgs(tc.args)

			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.expectErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(s.encCfg.Codec.UnmarshalJSON(outBuf.Bytes(), tc.expectResult))
				s.Require().NoError(err)
			}
		})
	}
}

func (s *CLITestSuite) TestGetCmdQuerySendEnabled() {
	cmd := cli.GetCmdQuerySendEnabled()
	cmd.SetOutput(io.Discard)

	testCases := []struct {
		name         string
		ctxGen       func() client.Context
		args         []string
		expectResult proto.Message
		expectErr    bool
	}{
		{
			"valid query",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QuerySendEnabledResponse{
					SendEnabled: []*types.SendEnabled{},
				})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&types.QuerySendEnabledResponse{},
			false,
		},
		{
			"valid query with denoms",
			func() client.Context {
				bz, _ := s.encCfg.Codec.Marshal(&types.QuerySendEnabledResponse{
					SendEnabled: []*types.SendEnabled{},
				})
				c := clitestutil.NewMockTendermintRPC(abci.ResponseQuery{
					Value: bz,
				})
				return s.baseCtx.WithClient(c)
			},
			[]string{
				"photon",
				"stake",
				fmt.Sprintf("--%s=json", flags.FlagOutput),
			},
			&types.QuerySendEnabledResponse{},
			false,
		},
	}

	for _, tc := range testCases {
		s.Run(tc.name, func() {
			var outBuf bytes.Buffer

			clientCtx := tc.ctxGen().WithOutput(&outBuf)
			ctx := svrcmd.CreateExecuteContext(context.Background())

			cmd.SetContext(ctx)
			cmd.SetArgs(tc.args)

			s.Require().NoError(client.SetCmdClientContextHandler(clientCtx, cmd))

			err := cmd.Execute()
			if tc.expectErr {
				s.Require().Error(err)
			} else {
				s.Require().NoError(s.encCfg.Codec.UnmarshalJSON(outBuf.Bytes(), tc.expectResult))
				s.Require().NoError(err)
			}
		})
	}
}
