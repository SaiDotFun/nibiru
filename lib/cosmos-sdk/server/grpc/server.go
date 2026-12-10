package grpc

import (
	"context"
	"fmt"
	"net"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/grpc/gogoreflection"
	reflection "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/grpc/reflection/v2alpha1"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/tx/amino" // Import amino.proto file for reflection
)

// StartGRPCServer starts a gRPC server on the given address.
func StartGRPCServer(clientCtx client.Context, app types.Application, cfg config.GRPCConfig, recorders ...*rpcmetrics.Recorder) (*grpc.Server, error) {
	maxSendMsgSize := cfg.MaxSendMsgSize
	if maxSendMsgSize == 0 {
		maxSendMsgSize = config.DefaultGRPCMaxSendMsgSize
	}

	maxRecvMsgSize := cfg.MaxRecvMsgSize
	if maxRecvMsgSize == 0 {
		maxRecvMsgSize = config.DefaultGRPCMaxRecvMsgSize
	}

	var observe rpcmetrics.Observer
	grpcSrv := grpc.NewServer(
		grpc.UnaryInterceptor(func(ctx context.Context, request any, info *grpc.UnaryServerInfo, next grpc.UnaryHandler) (any, error) {
			start := time.Now()
			response, err := next(ctx, request)
			if observe != nil {
				observe(info.FullMethod, grpcOutcome(err), time.Since(start))
			}
			return response, err
		}),
		grpc.ForceServerCodec(codec.NewProtoCodec(clientCtx.InterfaceRegistry).GRPCCodec()),
		grpc.MaxSendMsgSize(maxSendMsgSize),
		grpc.MaxRecvMsgSize(maxRecvMsgSize),
	)

	app.RegisterGRPCServer(grpcSrv)

	// Reflection allows consumers to build dynamic clients that can write to any
	// Cosmos SDK application without relying on application packages at compile
	// time.
	err := reflection.Register(grpcSrv, reflection.Config{
		SigningModes: func() map[string]int32 {
			modes := make(map[string]int32, len(clientCtx.TxConfig.SignModeHandler().Modes()))
			for _, m := range clientCtx.TxConfig.SignModeHandler().Modes() {
				modes[m.String()] = (int32)(m)
			}
			return modes
		}(),
		ChainID:           clientCtx.ChainID,
		SdkConfig:         sdk.GetConfig(),
		InterfaceRegistry: clientCtx.InterfaceRegistry,
	})
	if err != nil {
		return nil, err
	}

	// Reflection allows external clients to see what services and methods
	// the gRPC server exposes.
	gogoreflection.Register(grpcSrv)

	if len(recorders) != 0 && recorders[0] != nil {
		var methods []string
		for service, info := range grpcSrv.GetServiceInfo() {
			for _, method := range info.Methods {
				methods = append(methods, "/"+service+"/"+method.Name)
			}
		}
		observe = recorders[0].Register("sdk_grpc", methods)
	}

	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return nil, err
	}

	errCh := make(chan error)
	go func() {
		err = grpcSrv.Serve(listener)
		if err != nil {
			errCh <- fmt.Errorf("failed to serve: %w", err)
		}
	}()

	select {
	case err := <-errCh:
		return nil, err

	case <-time.After(types.ServerStartTime):
		// assume server started successfully
		return grpcSrv, nil
	}
}

func grpcOutcome(err error) rpcmetrics.Outcome {
	switch status.Code(err) {
	case codes.OK:
		return rpcmetrics.OK
	case codes.InvalidArgument:
		return rpcmetrics.InvalidRequest
	case codes.Unimplemented:
		return rpcmetrics.MethodNotFound
	case codes.DeadlineExceeded:
		return rpcmetrics.Deadline
	case codes.Canceled:
		return rpcmetrics.Canceled
	case codes.ResourceExhausted:
		return rpcmetrics.ResourceExhausted
	case codes.Internal, codes.Unknown, codes.DataLoss:
		return rpcmetrics.Internal
	default:
		return rpcmetrics.OtherError
	}
}
