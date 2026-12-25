package grpc

import (
	"fmt"
	"net"
	"net/http"
	"time"

	"github.com/improbable-eng/grpc-web/go/grpcweb"
	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
)

// StartGRPCWeb starts a gRPC-Web server on the given address.
func StartGRPCWeb(logger log.Logger, grpcSrv *grpc.Server, config config.Config) (*http.Server, error) {
	var options []grpcweb.Option
	if config.GRPCWeb.EnableUnsafeCORS {
		options = append(options,
			grpcweb.WithOriginFunc(func(origin string) bool {
				return true
			}),
		)
	}

	// Bind before returning, so a port in use fails the start and clients can
	// connect from here on.
	addr := config.GRPCWeb.Address
	if addr == "" {
		addr = ":http" // as http.Server.ListenAndServe does
	}
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, fmt.Errorf("[grpc] failed to serve: %w", err)
	}

	wrappedServer := grpcweb.WrapServer(grpcSrv, options...)
	grpcWebSrv := &http.Server{
		Addr:              listener.Addr().String(),
		Handler:           wrappedServer,
		ReadHeaderTimeout: 500 * time.Millisecond,
	}
	go serve(logger, "gRPC-Web", grpcWebSrv.Serve, listener)
	return grpcWebSrv, nil
}
