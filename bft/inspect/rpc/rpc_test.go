package rpc

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/config"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtnet "github.com/NibiruChain/nibiru/v2/bft/libs/net"
)

func newTestServer(t *testing.T) (srv Server, addr string) {
	t.Helper()
	port, err := cmtnet.GetFreePort()
	require.NoError(t, err)
	addr = fmt.Sprintf("127.0.0.1:%d", port)
	return Server{
		Addr:    "tcp://" + addr,
		Handler: http.NotFoundHandler(),
		Logger:  log.NewNopLogger(),
		Config:  config.TestRPCConfig(),
	}, addr
}

func requireAddressFree(t *testing.T, addr string) {
	t.Helper()
	listener, err := net.Listen("tcp", addr)
	require.NoError(t, err)
	require.NoError(t, listener.Close())
}

// slowListener takes a while to close, so a caller that does not wait for the
// close always sees closed as false.
type slowListener struct {
	net.Listener
	closed bool
}

func (l *slowListener) Close() error {
	time.Sleep(50 * time.Millisecond)
	l.closed = true
	return nil
}

func TestCloseOnDoneWaitsForClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	listener := &slowListener{}
	closeAndWait := closeOnDone(ctx, listener)
	cancel()
	closeAndWait()
	require.True(t, listener.closed)
}

func TestListenAndServeFreesAddress(t *testing.T) {
	srv, addr := newTestServer(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	require.ErrorIs(t, srv.ListenAndServe(ctx), net.ErrClosed)
	requireAddressFree(t, addr)
}

// ServeTLS does not close the listener when it cannot load the certificate.
func TestListenAndServeTLSFreesAddressOnBadCertificate(t *testing.T) {
	srv, addr := newTestServer(t)
	missing := filepath.Join(t.TempDir(), "missing.pem")
	err := srv.ListenAndServeTLS(context.Background(), missing, missing)
	require.ErrorIs(t, err, os.ErrNotExist)
	requireAddressFree(t, addr)
}
