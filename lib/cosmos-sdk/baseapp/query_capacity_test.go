package baseapp_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/testdata"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
)

type capacityQuery struct {
	testdata.QueryImpl
}

func (capacityQuery) SayHello(_ context.Context, req *testdata.SayHelloRequest) (*testdata.SayHelloResponse, error) {
	if req.Name == "at capacity" {
		return nil, sdkerrors.QueryCapacityError()
	}
	return nil, status.Error(codes.ResourceExhausted, sdkerrors.ErrQueryCapacity.Error())
}

func TestTypedQueryCapacitySurvivesABCI(t *testing.T) {
	suite := NewBaseAppSuite(t, func(app *baseapp.BaseApp) {
		testdata.RegisterQueryServer(app.GRPCQueryRouter(), capacityQuery{})
	})
	app := suite.baseApp
	app.InitChain(abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{Height: 1}})
	app.Commit()

	clientCtx := client.Context{}.WithClient(simulationNode{app: app.ABCIServer()})
	query := testdata.NewQueryClient(clientCtx)
	_, err := query.SayHello(t.Context(), &testdata.SayHelloRequest{Name: "at capacity"})
	require.True(t, sdkerrors.IsQueryCapacityError(err), "%v", err)
	_, err = query.SayHello(t.Context(), &testdata.SayHelloRequest{Name: "other error"})
	require.Error(t, err)
	require.False(t, sdkerrors.IsQueryCapacityError(err))
}
