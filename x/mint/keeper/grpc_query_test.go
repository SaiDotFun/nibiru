package keeper_test

import (
	"testing"

	sdkmath "cosmossdk.io/math"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/x/mint/keeper"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"

	"github.com/NibiruChain/nibiru/v2/x/mint"
)

type QueryServerSuite struct {
	suite.Suite

	nibiruApp *app.NibiruApp
	ctx       sdk.Context
}

func (s *QueryServerSuite) SetupSuite() {
	nibiruApp, ctx := setup()
	s.nibiruApp = nibiruApp
	s.ctx = ctx
}

func TestSuite_QueryServerSuite_RunAll(t *testing.T) {
	suite.Run(t, new(QueryServerSuite))
}

func (s *QueryServerSuite) TestQueryPeriod() {
	nibiruApp, ctx := s.nibiruApp, s.ctx

	resp, err := nibiruApp.InflationKeeper.Period(
		sdk.WrapSDKContext(ctx), &mint.QueryPeriodRequest{},
	)

	s.NoError(err)
	s.Assert().Equal(uint64(0), resp.Period)

	nibiruApp.InflationKeeper.CurrentPeriod.Next(ctx)

	resp, err = nibiruApp.InflationKeeper.Period(
		sdk.WrapSDKContext(ctx), &mint.QueryPeriodRequest{},
	)
	s.NoError(err)
	s.Assert().Equal(uint64(1), resp.Period)
}

func (s *QueryServerSuite) TestQuerySkippedEpochs() {
	nibiruApp, ctx := s.nibiruApp, s.ctx
	resp, err := nibiruApp.InflationKeeper.SkippedEpochs(
		sdk.WrapSDKContext(ctx), &mint.QuerySkippedEpochsRequest{},
	)

	s.Require().NoError(err)
	s.Assert().Equal(uint64(0), resp.SkippedEpochs)

	nibiruApp.InflationKeeper.NumSkippedEpochs.Next(ctx)

	resp, err = nibiruApp.InflationKeeper.SkippedEpochs(
		sdk.WrapSDKContext(ctx), &mint.QuerySkippedEpochsRequest{},
	)
	s.NoError(err)
	s.Assert().Equal(uint64(1), resp.SkippedEpochs)
}

func (s *QueryServerSuite) TestQueryEpochMintProvision() {
	nibiruApp, ctx := s.nibiruApp, s.ctx
	resp, err := nibiruApp.InflationKeeper.EpochMintProvision(
		sdk.WrapSDKContext(ctx), &mint.QueryEpochMintProvisionRequest{},
	)
	s.NoError(err)
	s.NotNil(resp)
}

func (s *QueryServerSuite) TestQueryInflationRate() {
	nibiruApp, ctx := s.nibiruApp, s.ctx
	resp, err := nibiruApp.InflationKeeper.InflationRate(
		sdk.WrapSDKContext(ctx), &mint.QueryInflationRateRequest{},
	)
	s.NoError(err)
	s.NotNil(resp)
}

func (s *QueryServerSuite) TestQueryCirculatingSupply() {
	nibiruApp, ctx := s.nibiruApp, s.ctx
	resp, err := nibiruApp.InflationKeeper.CirculatingSupply(
		sdk.WrapSDKContext(ctx), &mint.QueryCirculatingSupplyRequest{},
	)
	s.NoError(err)
	s.NotNil(resp)
}

func (s *QueryServerSuite) TestQueryParams() {
	nibiruApp, ctx := s.nibiruApp, s.ctx
	resp, err := nibiruApp.InflationKeeper.Params.Get(ctx)
	s.NoError(err)
	s.NotNil(resp)

	queryServer := keeper.NewQuerier(nibiruApp.InflationKeeper)

	resp2, err := queryServer.Params(sdk.WrapSDKContext(ctx), &mint.QueryParamsRequest{})
	s.NoError(err)
	s.NotNil(resp2)
}

// Contracts pay for native mint queries before the mint contract is registered.
func TestNativeMintQueryGas(t *testing.T) {
	nibiruApp, ctx := setup()
	k := nibiruApp.InflationKeeper
	params := k.GetParams(ctx)
	params.InflationEnabled = true
	k.Params.Set(ctx, params)
	require.NoError(t, nibiruApp.BankKeeper.MintCoins(ctx, mint.ModuleName,
		sdk.Coins{sdk.NewCoin(appconst.DENOM_UNIBI, sdkmath.NewInt(1_000_000_000_000))}))

	q := keeper.NewQuerier(k)
	check := func(name string, want uint64, query func(sdk.Context) error) {
		t.Run(name, func(t *testing.T) {
			c := ctx.WithGasMeter(sdk.NewGasMeter(10_000_000))
			require.NoError(t, query(c))
			require.Equal(t, want, c.GasMeter().GasConsumed())
		})
	}
	check("InflationRate", 7076, func(c sdk.Context) error {
		_, err := q.InflationRate(c, &mint.QueryInflationRateRequest{})
		return err
	})
	check("EpochMintProvision", 2705, func(c sdk.Context) error {
		_, err := q.EpochMintProvision(c, &mint.QueryEpochMintProvisionRequest{})
		return err
	})
	check("CirculatingSupply", 1063, func(c sdk.Context) error {
		_, err := q.CirculatingSupply(c, &mint.QueryCirculatingSupplyRequest{})
		return err
	})
	check("Period", 1051, func(c sdk.Context) error {
		_, err := q.Period(c, &mint.QueryPeriodRequest{})
		return err
	})
	check("SkippedEpochs", 1051, func(c sdk.Context) error {
		_, err := q.SkippedEpochs(c, &mint.QuerySkippedEpochsRequest{})
		return err
	})
	check("Params", 1654, func(c sdk.Context) error {
		_, err := q.Params(c, &mint.QueryParamsRequest{})
		return err
	})
}
