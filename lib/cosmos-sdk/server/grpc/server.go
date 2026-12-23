package grpc

import (
	"context"
	"errors"
	"net"
	"net/http"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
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
func StartGRPCServer(logger log.Logger, clientCtx client.Context, app types.Application, cfg config.GRPCConfig, recorders ...*rpcmetrics.Recorder) (*grpc.Server, error) {
	maxSendMsgSize := cfg.MaxSendMsgSize
	if maxSendMsgSize == 0 {
		maxSendMsgSize = config.DefaultGRPCMaxSendMsgSize
	}

	maxRecvMsgSize := cfg.MaxRecvMsgSize
	if maxRecvMsgSize == 0 {
		maxRecvMsgSize = config.DefaultGRPCMaxRecvMsgSize
	}

	grpcSrv := grpc.NewServer(
		grpc.ForceServerCodec(codec.NewProtoCodec(clientCtx.InterfaceRegistry).GRPCCodec()),
		grpc.MaxSendMsgSize(maxSendMsgSize),
		grpc.MaxRecvMsgSize(maxRecvMsgSize),
	)

	registrar := &observedServer{Server: grpcSrv}
	app.RegisterGRPCServer(registrar)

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
		registrar.observe = recorders[0].Register("sdk_grpc", registrar.methods)
	}

	listener, err := net.Listen("tcp", cfg.Address)
	if err != nil {
		return nil, err
	}

	// The listener is already bound, so clients can connect from here on.
	go serve(logger, "gRPC", grpcSrv.Serve, listener)
	return grpcSrv, nil
}

// serve runs until the server stops. It logs the reason, unless the server was
// stopped on purpose.
func serve(logger log.Logger, name string, run func(net.Listener) error, listener net.Listener) {
	err := run(listener)
	if err == nil || errors.Is(err, grpc.ErrServerStopped) || errors.Is(err, http.ErrServerClosed) {
		return
	}
	logger.Error(name+" server stopped", "error", err.Error())
}

// The SDK query wrapper supplies its own interceptors to generated methods.
// Wrap the registered handler to observe the result of the entire SDK call.
type observedServer struct {
	*grpc.Server
	observe rpcmetrics.Observer
	methods []string
}

func (s *observedServer) RegisterService(desc *grpc.ServiceDesc, service any) {
	observed := *desc
	observed.Methods = append([]grpc.MethodDesc(nil), desc.Methods...)
	for i, method := range desc.Methods {
		fullName := "/" + desc.ServiceName + "/" + method.MethodName
		s.methods = append(s.methods, fullName)
		observed.Methods[i].Handler = func(srv any, ctx context.Context, decode func(any) error, interceptor grpc.UnaryServerInterceptor) (any, error) {
			if s.observe == nil {
				return method.Handler(srv, ctx, decode, interceptor)
			}
			start := time.Now()
			result, err := method.Handler(srv, ctx, decode, interceptor)
			s.observe(fullName, grpcOutcome(err), time.Since(start))
			return result, err
		}
	}
	s.Server.RegisterService(&observed, service)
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
