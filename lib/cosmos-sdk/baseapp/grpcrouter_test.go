package baseapp_test

import (
	"context"
	"net"
	"os"
	"sync"
	"testing"
	"time"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	coretypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"

	"cosmossdk.io/depinject"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/runtime"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/testdata"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	sdkerrors "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/errors"
	txtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
)

type simulationNode struct {
	client.TendermintRPC
	app abci.Application
}

func (node simulationNode) ABCIQueryWithOptions(
	ctx context.Context, path string, data bytes.HexBytes, opts cmtrpcclient.ABCIQueryOptions,
) (*coretypes.ResultABCIQuery, error) {
	response, err := node.app.Query(ctx, &abci.RequestQuery{Path: path, Data: data, Height: opts.Height, Prove: opts.Prove})
	if err != nil {
		return nil, err
	}
	return &coretypes.ResultABCIQuery{Response: *response}, nil
}

func TestSimulationPendingCommitAcrossRPC(t *testing.T) {
	app := baseapp.NewBaseApp(t.Name(), defaultLogger(), dbm.NewMemDB(),
		func([]byte) (sdk.Tx, error) { return nil, sdkerrors.ErrTxDecode.Wrap("undecodable") })
	app.SetParamStore(&paramStore{db: dbm.NewMemDB()})
	registry := types.NewInterfaceRegistry()
	app.SetInterfaceRegistry(registry)
	service := authtx.NewTxServer(client.Context{}, app.Simulate, registry)
	txtypes.RegisterServiceServer(app.GRPCQueryRouter(), service)

	ctx := t.Context()
	transport := app.ABCIServer()
	_, err := transport.InitChain(ctx, &abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	require.NoError(t, err)
	_, err = transport.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: 1, Time: time.Unix(100, 0)})
	require.NoError(t, err)
	_, err = transport.Commit(ctx, &abci.RequestCommit{})
	require.NoError(t, err)
	_, err = transport.FinalizeBlock(ctx, &abci.RequestFinalizeBlock{Height: 2, Time: time.Unix(101, 0)})
	require.NoError(t, err)

	req := &txtypes.SimulateRequest{TxBytes: []byte("not a tx")}
	_, directErr := service.Simulate(ctx, req)
	require.Equal(t, codes.Aborted, status.Code(directErr))
	conn := client.Context{}.WithClient(simulationNode{app: transport})
	_, err = txtypes.NewServiceClient(conn).Simulate(ctx, req)
	require.Equal(t, status.Convert(directErr), status.Convert(err))
	require.Equal(t, sdkerrors.ErrBlockCommitPending.Error(), status.Convert(err).Message())

	_, err = transport.Commit(ctx, &abci.RequestCommit{})
	require.NoError(t, err)
	_, err = txtypes.NewServiceClient(conn).Simulate(ctx, req)
	require.Equal(t, codes.Unknown, status.Code(err))
	require.ErrorContains(t, err, "undecodable")
}

const queryProvenancePath = "/testpb.Query/SayHello"

type provenanceQuery struct {
	testdata.QueryImpl
	router *baseapp.GRPCQueryRouter
}

func (q provenanceQuery) SayHello(ctx context.Context, req *testdata.SayHelloRequest) (*testdata.SayHelloResponse, error) {
	external := req.Name == "outer"
	state := sdk.UnwrapSDKContext(ctx)
	if sdk.IsExternalQueryContext(ctx) != external || sdk.IsExternalQueryContext(state) {
		return nil, status.Error(codes.Internal, "incorrect query provenance")
	}
	if external {
		inner, err := (&testdata.SayHelloRequest{Name: "inner"}).Marshal()
		if err != nil {
			return nil, err
		}
		_, err = q.router.Route(queryProvenancePath)(state, abci.RequestQuery{Data: inner})
		if err != nil {
			return nil, err
		}
	}
	return q.QueryImpl.SayHello(ctx, req)
}

func TestExternalQueryProvenanceStaysAtIngress(t *testing.T) {
	suite := NewBaseAppSuite(t, func(app *baseapp.BaseApp) {
		router := app.GRPCQueryRouter()
		testdata.RegisterQueryServer(router, provenanceQuery{router: router})
	})
	app := suite.baseApp
	app.InitChain(abci.RequestInitChain{ConsensusParams: &tmproto.ConsensusParams{}})
	app.BeginBlock(sdk.RequestBeginBlock{Header: tmproto.Header{Height: 1}})
	app.Commit()

	request := &testdata.SayHelloRequest{Name: "outer"}
	data, err := request.Marshal()
	require.NoError(t, err)
	response, err := app.ABCIServer().Query(t.Context(), &abci.RequestQuery{Path: queryProvenancePath, Data: data})
	require.NoError(t, err)
	require.True(t, response.IsOK(), response.Log)

	listener := bufconn.Listen(1024 * 1024)
	server := grpc.NewServer()
	app.RegisterGRPCServer(server)
	t.Cleanup(server.Stop)
	go func() { _ = server.Serve(listener) }()
	conn, err := grpc.NewClient("passthrough:///query-provenance",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = testdata.NewQueryClient(conn).SayHello(ctx, request)
	require.NoError(t, err)
}

func TestGRPCQueryRouter(t *testing.T) {
	qr := baseapp.NewGRPCQueryRouter()
	interfaceRegistry := testdata.NewTestInterfaceRegistry()
	qr.SetInterfaceRegistry(interfaceRegistry)
	testdata.RegisterQueryServer(qr, testdata.QueryImpl{})
	helper := &baseapp.QueryServiceTestHelper{
		GRPCQueryRouter: qr,
		Ctx:             sdk.Context{}.WithContext(context.Background()),
	}
	client := testdata.NewQueryClient(helper)

	res, err := client.Echo(context.Background(), &testdata.EchoRequest{Message: "hello"})
	require.Nil(t, err)
	require.NotNil(t, res)
	require.Equal(t, "hello", res.Message)

	res, err = client.Echo(context.Background(), nil)
	require.Nil(t, err)
	require.Empty(t, res.Message)

	res2, err := client.SayHello(context.Background(), &testdata.SayHelloRequest{Name: "Foo"})
	require.Nil(t, err)
	require.NotNil(t, res)
	require.Equal(t, "Hello Foo!", res2.Greeting)

	spot := &testdata.Dog{Name: "Spot", Size_: "big"}
	any, err := types.NewAnyWithValue(spot)
	require.NoError(t, err)
	res3, err := client.TestAny(context.Background(), &testdata.TestAnyRequest{AnyAnimal: any})
	require.NoError(t, err)
	require.NotNil(t, res3)
	require.Equal(t, spot, res3.HasAnimal.Animal.GetCachedValue())
}

func TestRegisterQueryServiceTwice(t *testing.T) {
	// Setup baseapp.
	var appBuilder *runtime.AppBuilder
	err := depinject.Inject(makeMinimalConfig(), &appBuilder)
	require.NoError(t, err)
	db := dbm.NewMemDB()
	app := appBuilder.Build(log.NewTMLogger(log.NewSyncWriter(os.Stdout)), db, nil)

	// First time registering service shouldn't panic.
	require.NotPanics(t, func() {
		testdata.RegisterQueryServer(
			app.GRPCQueryRouter(),
			testdata.QueryImpl{},
		)
	})

	// Second time should panic.
	require.Panics(t, func() {
		testdata.RegisterQueryServer(
			app.GRPCQueryRouter(),
			testdata.QueryImpl{},
		)
	})
}

// Tests that we don't have data races per
// https://github.com/cosmos/cosmos-sdk/issues/10324
// but with the same client connection being used concurrently.
func TestQueryDataRaces_sameConnectionToSameHandler(t *testing.T) {
	var mu sync.Mutex
	var helper *baseapp.QueryServiceTestHelper
	makeClientConn := func(qr *baseapp.GRPCQueryRouter) *baseapp.QueryServiceTestHelper {
		mu.Lock()
		defer mu.Unlock()

		if helper == nil {
			helper = &baseapp.QueryServiceTestHelper{
				GRPCQueryRouter: qr,
				Ctx:             sdk.Context{}.WithContext(context.Background()),
			}
		}
		return helper
	}
	testQueryDataRacesSameHandler(t, makeClientConn)
}

// Tests that we don't have data races per
// https://github.com/cosmos/cosmos-sdk/issues/10324
// but with unique client connections requesting from the same handler concurrently.
func TestQueryDataRaces_uniqueConnectionsToSameHandler(t *testing.T) {
	// Return a new handler for every single call.
	testQueryDataRacesSameHandler(t, func(qr *baseapp.GRPCQueryRouter) *baseapp.QueryServiceTestHelper {
		return &baseapp.QueryServiceTestHelper{
			GRPCQueryRouter: qr,
			Ctx:             sdk.Context{}.WithContext(context.Background()),
		}
	})
}

func testQueryDataRacesSameHandler(t *testing.T, makeClientConn func(*baseapp.GRPCQueryRouter) *baseapp.QueryServiceTestHelper) {
	t.Parallel()

	qr := baseapp.NewGRPCQueryRouter()
	interfaceRegistry := testdata.NewTestInterfaceRegistry()
	qr.SetInterfaceRegistry(interfaceRegistry)
	testdata.RegisterQueryServer(qr, testdata.QueryImpl{})

	// The goal is to invoke the router concurrently and check for any data races.
	// 0. Run with: go test -race
	// 1. Synchronize every one of the 1,000 goroutines waiting to all query at the
	//    same time.
	// 2. Once the greenlight is given, perform a query through the router.
	var wg sync.WaitGroup
	defer wg.Wait()

	greenlight := make(chan bool)
	n := 1000
	ready := make(chan bool, n)
	go func() {
		for i := 0; i < n; i++ {
			<-ready
		}
		close(greenlight)
	}()

	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()

			// Wait until we get the green light to start.
			ready <- true
			<-greenlight

			client := testdata.NewQueryClient(makeClientConn(qr))
			res, err := client.Echo(context.Background(), &testdata.EchoRequest{Message: "hello"})
			require.Nil(t, err)
			require.NotNil(t, res)
			require.Equal(t, "hello", res.Message)

			res, err = client.Echo(context.Background(), nil)
			require.Nil(t, err)
			require.Empty(t, res.Message)

			res2, err := client.SayHello(context.Background(), &testdata.SayHelloRequest{Name: "Foo"})
			require.Nil(t, err)
			require.NotNil(t, res)
			require.Equal(t, "Hello Foo!", res2.Greeting)

			spot := &testdata.Dog{Name: "Spot", Size_: "big"}
			any, err := types.NewAnyWithValue(spot)
			require.NoError(t, err)
			res3, err := client.TestAny(context.Background(), &testdata.TestAnyRequest{AnyAnimal: any})
			require.NoError(t, err)
			require.NotNil(t, res3)
			require.Equal(t, spot, res3.HasAnimal.Animal.GetCachedValue())
		}()
	}
}
