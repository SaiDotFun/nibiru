package grpc

import (
	"bytes"
	"net"
	"net/http"
	"strings"
	"testing"

	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
)

func TestStartGRPCWebAcceptsOnReturnAndRejectsUsedPort(t *testing.T) {
	cfg := config.Config{}
	cfg.GRPCWeb.Address = "127.0.0.1:0"
	srv, err := StartGRPCWeb(log.NewNopLogger(), grpc.NewServer(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()

	conn, err := net.Dial("tcp", srv.Addr)
	if err != nil {
		t.Fatal(err)
	}
	conn.Close()

	cfg.GRPCWeb.Address = srv.Addr
	if second, err := StartGRPCWeb(log.NewNopLogger(), grpc.NewServer(), cfg); err == nil {
		second.Close()
		t.Fatal("started on a port that is in use")
	}
}

func TestServeLogsOnlyUnexpectedStops(t *testing.T) {
	grpcSrv, webSrv := grpc.NewServer(), &http.Server{}
	stoppedEarly := grpc.NewServer()
	stoppedEarly.Stop()
	closeWeb := func() { _ = webSrv.Close() }
	for _, tc := range []struct {
		name string
		run  func(net.Listener) error
		stop func() // nil if the listener fails instead
		want string
	}{
		{name: "gRPC stopped", run: grpcSrv.Serve, stop: grpcSrv.Stop},
		{name: "gRPC stopped before it serves", run: stoppedEarly.Serve, stop: func() {}},
		{name: "gRPC-Web closed", run: webSrv.Serve, stop: closeWeb},
		{name: "gRPC fails", run: grpc.NewServer().Serve, want: "gRPC fails server stopped"},
		{name: "gRPC-Web fails", run: new(http.Server).Serve, want: "gRPC-Web fails server stopped"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			defer listener.Close()
			var logs bytes.Buffer
			done := make(chan struct{})
			go func() {
				defer close(done)
				serve(log.NewTMLogger(&logs), tc.name, tc.run, listener)
			}()
			if tc.stop != nil {
				tc.stop()
			} else {
				listener.Close()
			}
			<-done
			if got := logs.String(); (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
				t.Fatalf("want a log line with %q, got %q", tc.want, got)
			}
		})
	}
}
