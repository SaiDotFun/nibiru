package grpc

import (
	"net"
	"testing"

	"google.golang.org/grpc"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/config"
)

func TestStartGRPCWebAcceptsOnReturnAndRejectsUsedPort(t *testing.T) {
	cfg := config.Config{}
	cfg.GRPCWeb.Address = "127.0.0.1:0"
	srv, err := StartGRPCWeb(grpc.NewServer(), cfg)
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
	if second, err := StartGRPCWeb(grpc.NewServer(), cfg); err == nil {
		second.Close()
		t.Fatal("started on a port that is in use")
	}
}
