package evmstate

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	proto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/evm"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

func TestEthCallAdmissionRejectsFullAndCanceledRequests(t *testing.T) {
	var keeper Keeper
	keeper.ConfigureEthCallQueries(0, 0, 1)
	require.Equal(t, config.DefaultEthCallGasLimit, keeper.ethCallGasCap)
	ctx := sdk.NewContext(nil, proto.Header{}, false, log.NewNopLogger())
	req := &evm.EthCallRequest{Args: []byte("invalid json")}
	keeper.simulationSlots <- struct{}{}
	_, err := keeper.EthCall(sdk.WrapExternalQueryContext(t.Context(), ctx), req)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	_, err = keeper.EthCall(ctx, req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))

	requestCtx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = keeper.EthCall(sdk.WrapExternalQueryContext(requestCtx, ctx), req)
	require.Equal(t, codes.Canceled, status.Code(err))
	_, err = keeper.EthCall(ctx.WithContext(requestCtx), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Len(t, keeper.simulationSlots, 1)
	<-keeper.simulationSlots

	_, err = keeper.EthCall(sdk.WrapExternalQueryContext(t.Context(), ctx), req)
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Empty(t, keeper.simulationSlots)
}
