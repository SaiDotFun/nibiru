package server

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"

	"github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/service"
)

const stopTimeout = 10 * time.Second

// blockingApp holds each CheckTx until release is closed, then runs end.
type blockingApp struct {
	types.BaseApplication
	started  chan struct{}
	release  chan struct{}
	end      func() error
	calls    atomic.Int32
	finished atomic.Int32
}

func newBlockingApp() *blockingApp {
	return &blockingApp{
		started: make(chan struct{}, 10),
		release: make(chan struct{}),
		end:     func() error { return nil },
	}
}

func (app *blockingApp) CheckTx(context.Context, *types.RequestCheckTx) (*types.ResponseCheckTx, error) {
	app.calls.Add(1)
	app.started <- struct{}{}
	<-app.release
	app.finished.Add(1)
	return &types.ResponseCheckTx{}, app.end()
}

func startServer(t *testing.T, transport string, app types.Application) (service.Service, string) {
	addr := "unix://" + filepath.Join(t.TempDir(), "abci.sock")
	s, err := NewServer(addr, transport, app)
	require.NoError(t, err)
	require.NoError(t, s.Start())
	t.Cleanup(func() { _ = s.Stop() })
	return s, addr
}

func stopInBackground(s service.Service) <-chan error {
	stopped := make(chan error, 1)
	go func() { stopped <- s.Stop() }()
	return stopped
}

func waitFor[T any](t *testing.T, ch <-chan T, what string) (v T) {
	t.Helper()
	select {
	case v = <-ch:
	case <-time.After(stopTimeout):
		t.Fatal("timed out waiting for " + what)
	}
	return v
}

func requireStillRunning(t *testing.T, stopped <-chan error) {
	t.Helper()
	select {
	case <-stopped:
		t.Fatal("Stop returned while a request was running")
	case <-time.After(200 * time.Millisecond):
	}
}

// serveCheckTxs handles n requests that are all in the read buffer already.
func serveCheckTxs(t *testing.T, s service.Service, n int, responses chan<- *types.Response) <-chan struct{} {
	var input bytes.Buffer
	for range n {
		require.NoError(t, types.WriteMessage(types.ToRequestCheckTx(&types.RequestCheckTx{}), &input))
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.(*SocketServer).handleRequests(make(chan error, 2), &input, responses)
	}()
	return done
}

func TestSocketServerStopWaitsForRunningRequest(t *testing.T) {
	app := newBlockingApp()
	s, _ := startServer(t, "socket", app)
	done := serveCheckTxs(t, s, 2, make(chan *types.Response, 2))
	waitFor(t, app.started, "the first request")

	stopped := stopInBackground(s)
	requireStillRunning(t, stopped)
	// The next request may still win the lock before Stop. Then Stop waits for it too.
	close(app.release)
	require.NoError(t, waitFor(t, stopped, "Stop"))
	finished := app.finished.Load()
	require.Equal(t, app.calls.Load(), finished, "a request was running when Stop returned")
	require.GreaterOrEqual(t, finished, int32(1))

	waitFor(t, done, "the connection's handler")
	require.Equal(t, finished, app.calls.Load(), "a request started after Stop")

	// The same holds for a connection that is served only now.
	waitFor(t, serveCheckTxs(t, s, 1, make(chan *types.Response, 1)), "the late connection")
	require.Equal(t, finished, app.calls.Load(), "a request started after Stop")
}

func TestSocketServerStopsAfterFailedRequest(t *testing.T) {
	for name, end := range map[string]func() error{
		"error": func() error { return errors.New("request failed") },
		"panic": func() error { panic("request panicked") },
	} {
		t.Run(name, func(t *testing.T) {
			app := newBlockingApp()
			app.end = end
			s, _ := startServer(t, "socket", app)
			done := serveCheckTxs(t, s, 1, make(chan *types.Response, 1))
			waitFor(t, app.started, "the request")
			stopped := stopInBackground(s)
			close(app.release)
			require.NoError(t, waitFor(t, stopped, "Stop"))
			waitFor(t, done, "the connection's handler")
		})
	}
}

// Nothing reads the responses of a connection that failed. Stop must not wait
// for a response that cannot be delivered.
func TestSocketServerStopsWithUnreadResponse(t *testing.T) {
	app := newBlockingApp()
	close(app.release)
	s, _ := startServer(t, "socket", app)
	responses := make(chan *types.Response)
	done := serveCheckTxs(t, s, 1, responses)
	waitFor(t, app.started, "the request")
	require.NoError(t, waitFor(t, stopInBackground(s), "Stop"))
	waitFor(t, responses, "the response")
	waitFor(t, done, "the connection's handler")
}

func TestGRPCServerStopWaitsForRunningRequest(t *testing.T) {
	app := newBlockingApp()
	s, addr := startServer(t, "grpc", app)
	conn, err := grpc.NewClient(addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	defer conn.Close()
	client := types.NewABCIClient(conn)
	go func() { _, _ = client.CheckTx(context.Background(), &types.RequestCheckTx{}) }()
	waitFor(t, app.started, "the request")

	stopped := stopInBackground(s)
	requireStillRunning(t, stopped)
	close(app.release)
	require.NoError(t, waitFor(t, stopped, "Stop"))
	require.Equal(t, int32(1), app.finished.Load())

	_, err = client.CheckTx(context.Background(), &types.RequestCheckTx{})
	require.Error(t, err)
	require.Equal(t, int32(1), app.calls.Load())
}
