package connection

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/03-connection/keeper"
	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/03-connection/types"
	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/core/exported"
)

// InitGenesis initializes the ibc connection submodule's state from a provided genesis
// state.
func InitGenesis(ctx sdk.Context, k keeper.Keeper, gs types.GenesisState) {
	for _, connection := range gs.Connections {
		conn := types.NewConnectionEnd(connection.State, connection.ClientId, connection.Counterparty, connection.Versions, connection.DelayPeriod)
		k.SetConnection(ctx, connection.Id, conn)
	}
	for _, connPaths := range gs.ClientConnectionPaths {
		k.SetClientConnectionPaths(ctx, connPaths.ClientId, connPaths.Paths)
	}
	k.SetNextConnectionSequence(ctx, gs.NextConnectionSequence)
	k.SetParams(ctx, gs.Params)

	k.CreateSentinelLocalhostConnection(ctx)
}

// ExportGenesis returns the ibc connection submodule's exported genesis. It
// leaves out the sentinel localhost connection: InitGenesis creates it again,
// and GenesisState.Validate rejects its ID, so an export that kept it would
// fail validate-genesis.
func ExportGenesis(ctx sdk.Context, k keeper.Keeper) types.GenesisState {
	var connections []types.IdentifiedConnection
	for _, conn := range k.GetAllConnections(ctx) {
		if conn.Id != exported.LocalhostConnectionID {
			connections = append(connections, conn)
		}
	}
	return types.GenesisState{
		Connections:            connections,
		ClientConnectionPaths:  k.GetAllClientConnectionPaths(ctx),
		NextConnectionSequence: k.GetNextConnectionSequence(ctx),
		Params:                 k.GetParams(ctx),
	}
}
