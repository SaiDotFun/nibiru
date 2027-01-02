package sdkapp

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	nodeservice "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/grpc/node"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/grpc/tmservice"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/api"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
	servertypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	pruningtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/pruning/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/network"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/testdata"
	authtx "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/tx"
)

// NetworkConfig runs each validator with its own SDK app and query fixture.
func NetworkConfig() network.Config {
	cfg := network.DefaultConfig(func() network.TestFixture {
		enc, basics := encoding()
		return network.TestFixture{EncodingConfig: enc, GenesisState: basics.DefaultGenesis(enc.Codec)}
	})
	cfg.AppConstructor = func(val network.ValidatorI) servertypes.Application {
		app := build(Config{BaseAppOption: func(b *baseapp.BaseApp) {
			baseapp.SetChainID(cfg.ChainID)(b)
			baseapp.SetPruning(pruningtypes.NewPruningOptionsFromString(val.GetAppConfig().Pruning))(b)
			baseapp.SetMinGasPrices(val.GetAppConfig().MinGasPrices)(b)
		}})
		testdata.RegisterQueryServer(app.GRPCQueryRouter(), testdata.QueryImpl{})
		return app
	}
	return cfg
}

func (a *App) RegisterAPIRoutes(apiSvr *api.Server, _ config.APIConfig) {
	clientCtx := apiSvr.ClientCtx
	// Register new tx routes from grpc-gateway.
	authtx.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register new tendermint queries routes from grpc-gateway.
	tmservice.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register node gRPC service for grpc-gateway.
	nodeservice.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)

	// Register grpc-gateway routes for all modules.
	a.basics.RegisterGRPCGatewayRoutes(clientCtx, apiSvr.GRPCGatewayRouter)
}

// RegisterTxService implements the Application.RegisterTxService method.
func (a *App) RegisterTxService(clientCtx client.Context) {
	authtx.RegisterTxService(a.GRPCQueryRouter(), clientCtx, a.Simulate, a.InterfaceRegistry)
}

// RegisterTendermintService implements the Application.RegisterTendermintService method.
func (a *App) RegisterTendermintService(clientCtx client.Context) {
	tmservice.RegisterTendermintService(
		clientCtx,
		a.GRPCQueryRouter(),
		a.InterfaceRegistry,
		a.Query,
	)
}

// RegisterNodeService registers the node gRPC service on the app gRPC router.
func (a *App) RegisterNodeService(clientCtx client.Context) {
	nodeservice.RegisterNodeService(clientCtx, a.GRPCQueryRouter())
}
