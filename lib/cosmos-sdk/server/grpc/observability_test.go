package grpc

import (
	"context"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"

	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
)

func TestObserverWrapsSDKHandlersThatIgnoreTheServerInterceptor(t *testing.T) {
	listener := bufconn.Listen(1024 * 1024)
	defer listener.Close()
	server := &observedServer{Server: grpc.NewServer()}
	defer server.Stop()
	const method = "/fixture.Query/Raw"
	observed := make(chan string, 1)
	server.observe = func(name string, outcome rpcmetrics.Outcome, _ time.Duration) {
		if outcome == rpcmetrics.OK {
			observed <- name
		}
	}
	server.RegisterService(&grpc.ServiceDesc{
		ServiceName: "fixture.Query",
		HandlerType: (*interface{})(nil),
		Methods: []grpc.MethodDesc{{
			MethodName: "Raw",
			Handler: func(_ any, _ context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
				req := new(emptypb.Empty)
				return req, decode(req)
			},
		}},
	}, struct{}{})
	go func() { _ = server.Serve(listener) }()

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	conn, err := grpc.NewClient("passthrough:///fixture",
		grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) {
			return listener.DialContext(ctx)
		}),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err := conn.Invoke(ctx, method, &emptypb.Empty{}, &emptypb.Empty{}); err != nil {
		t.Fatal(err)
	}
	select {
	case name := <-observed:
		if name != method {
			t.Fatalf("observed %q, want %q", name, method)
		}
	case <-ctx.Done():
		t.Fatal("registered handler did not emit an RPC observation")
	}
}
