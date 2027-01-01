package keeper

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// TestIBCRetired checks that contracts with IBC entry points still
// instantiate, get no port, and that IBC messages and queries fail.
func TestIBCRetired(t *testing.T) {
	ctx, keepers := CreateTestInput(t, false, AvailableCapabilities)
	example := InstantiateIBCReflectContract(t, ctx, keepers)
	require.Empty(t, keepers.WasmKeeper.GetContractInfo(ctx, example.Contract).IBCPortID)

	plugins := DefaultQueryPlugins(nil, nil, nil, keepers.WasmKeeper)
	_, err := plugins.HandleQuery(ctx, example.Contract, wvm.QueryRequest{
		IBC: &wvm.IBCQuery{PortID: &wvm.PortIDQuery{}},
	})
	var unsupported wvm.UnsupportedRequest
	require.ErrorAs(t, err, &unsupported)

	for name, msg := range map[string]*wvm.IBCMsg{
		"transfer":      {Transfer: &wvm.TransferMsg{ChannelID: "channel-0", ToAddress: "osmo1", Amount: wvm.NewCoin(1, "unibi")}},
		"send packet":   {SendPacket: &wvm.SendPacketMsg{ChannelID: "channel-0", Data: []byte("x")}},
		"close channel": {CloseChannel: &wvm.CloseChannelMsg{ChannelID: "channel-0"}},
	} {
		_, _, err := keepers.WasmKeeper.messenger.DispatchMsg(ctx, example.Contract, "", wvm.CosmosMsg{IBC: msg})
		require.ErrorIs(t, err, types.ErrUnknownMsg, name)
	}
}
