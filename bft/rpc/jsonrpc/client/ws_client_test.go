package client

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/service"
	cmtsync "github.com/NibiruChain/nibiru/v2/bft/libs/sync"
	types "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

var wsCallTimeout = 5 * time.Second

func TestWSClientSecureWebSocketURLUsesTLS(t *testing.T) {
	server := httptest.NewTLSServer(&myHandler{})
	defer server.Close()
	node := "wss" + strings.TrimPrefix(server.URL, "https")
	client, err := NewWS(node, "/websocket", InitialDialContext(t.Context()))
	require.NoError(t, err)
	if err = client.Start(); err == nil {
		require.NoError(t, client.Stop())
	} else {
		// The test certificate may be untrusted, but the client must reach TLS.
		var verifyErr *tls.CertificateVerificationError
		require.ErrorAs(t, err, &verifyErr)
	}
}

func TestWSClientShutdownWithPendingReconnect(t *testing.T) {
	base := service.NewBaseService(nil, "test", &service.BaseService{})
	client := &WSClient{BaseService: *base, reconnectAfter: make(chan error, 1)}
	require.NoError(t, client.BaseService.Start())
	first := errors.New("read failed")
	client.requestReconnect(first)
	require.NoError(t, client.BaseService.Stop())
	done := make(chan struct{})
	go func() {
		client.requestReconnect(errors.New("write failed"))
		close(done)
	}()
	select {
	case <-done:
		require.ErrorIs(t, <-client.reconnectAfter, first)
	case <-time.After(time.Second):
		t.Fatal("write failure blocked shutdown")
	}
}

func TestWSClientPongsKeepIdleConnectionOpen(t *testing.T) {
	server := httptest.NewServer(&myHandler{})
	defer server.Close()
	const readWait = 300 * time.Millisecond
	client, err := NewWS(server.URL, "/websocket", ReadWait(readWait),
		PingPeriod(25*time.Millisecond), DisableReconnect())
	require.NoError(t, err)
	require.NoError(t, client.Start())
	defer client.Stop()

	select {
	case <-client.Quit():
		t.Fatal("idle WebSocket closed despite receiving pongs")
	case <-time.After(2 * readWait):
	}
	call(t, "still_connected", client)
	select {
	case response, ok := <-client.ResponsesCh:
		require.True(t, ok)
		require.Nil(t, response.Error)
	case <-time.After(readWait):
		t.Fatal("idle WebSocket did not respond")
	}
}

type myHandler struct {
	closeConnAfterRead bool
	mtx                cmtsync.RWMutex
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
}

func (h *myHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		panic(err)
	}
	defer conn.Close()
	for {
		messageType, in, err := conn.ReadMessage()
		if err != nil {
			return
		}

		var req types.RPCRequest
		err = json.Unmarshal(in, &req)
		if err != nil {
			panic(err)
		}

		h.mtx.RLock()
		if h.closeConnAfterRead {
			if err := conn.Close(); err != nil {
				panic(err)
			}
		}
		h.mtx.RUnlock()

		res := json.RawMessage(`{}`)
		emptyRespBytes, _ := json.Marshal(types.RPCResponse{Result: res, ID: req.ID})
		if err := conn.WriteMessage(messageType, emptyRespBytes); err != nil {
			return
		}
	}
}

func TestWSClientReconnectsAfterReadFailure(t *testing.T) {
	var wg sync.WaitGroup

	// start server
	h := &myHandler{}
	s := httptest.NewServer(h)
	defer s.Close()

	c := startClient(t, "//"+s.Listener.Addr().String())
	defer c.Stop() //nolint:errcheck // ignore for tests

	wg.Add(1)
	go callWgDoneOnResult(t, c, &wg)

	h.mtx.Lock()
	h.closeConnAfterRead = true
	h.mtx.Unlock()

	// results in WS read error, no send retry because write succeeded
	call(t, "a", c)

	// expect to reconnect almost immediately
	time.Sleep(10 * time.Millisecond)
	h.mtx.Lock()
	h.closeConnAfterRead = false
	h.mtx.Unlock()

	// should succeed
	call(t, "b", c)

	wg.Wait()
}

// connServer passes each server side connection to the test.
func connServer(t *testing.T) (addr string, conns chan *websocket.Conn) {
	conns = make(chan *websocket.Conn, 10)
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return // Not a WSClient. Another program can call this port.
		}
		conns <- conn
	}))
	t.Cleanup(s.Close)
	return s.URL, conns
}

func nextConn(t *testing.T, conns chan *websocket.Conn) *websocket.Conn {
	t.Helper()
	select {
	case conn := <-conns:
		t.Cleanup(func() { conn.Close() })
		return conn
	case <-time.After(wsCallTimeout):
		t.Fatal("client did not connect")
		return nil
	}
}

// resetConn ends the connection with a TCP reset, without a close message.
func resetConn(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	require.NoError(t, conn.NetConn().(*net.TCPConn).SetLinger(0))
	require.NoError(t, conn.Close())
}

func TestWSClientReconnectsAfterReset(t *testing.T) {
	addr, conns := connServer(t)
	c, err := NewWS(addr, "/websocket", PingPeriod(time.Hour))
	require.NoError(t, err)
	require.NoError(t, c.Start())
	defer c.Stop() //nolint:errcheck // ignore for tests

	resetConn(t, nextConn(t, conns))
	resetAt := time.Now()
	// The client sends nothing, so only the reader can notice the reset.
	conn := nextConn(t, conns)
	// The backoff before the first redial keeps repeated resets from looping.
	require.GreaterOrEqual(t, time.Since(resetAt), time.Second)

	// The new connection works in both directions.
	call(t, "a", c)
	var req types.RPCRequest
	require.NoError(t, conn.ReadJSON(&req))
	require.Equal(t, "a", req.Method)
	require.NoError(t, conn.WriteJSON(types.RPCResponse{JSONRPC: "2.0", ID: req.ID, Result: json.RawMessage(`{}`)}))
	select {
	case resp := <-c.ResponsesCh:
		require.Equal(t, req.ID, resp.ID)
	case <-time.After(wsCallTimeout):
		t.Fatal("no response after the reconnect")
	}

	// The reader and the writer can both report one lost connection. That
	// reconnects once.
	resetConn(t, conn)
	call(t, "b", c)
	nextConn(t, conns)
	select {
	case <-conns:
		t.Fatal("client reconnected twice")
	case <-time.After(3 * time.Second):
	}
}

// The EVM server calls OnStart directly, so IsRunning is false for its client.
func TestWSClientStartedWithOnStartReconnects(t *testing.T) {
	addr, conns := connServer(t)
	c, err := NewWS(addr, "/websocket", MaxReconnectAttempts(0))
	require.NoError(t, err)
	require.NoError(t, c.OnStart())

	resetConn(t, nextConn(t, conns))
	conn := nextConn(t, conns)
	call(t, "a", c)
	var req types.RPCRequest
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wsCallTimeout)))
	require.NoError(t, conn.ReadJSON(&req))
	require.Equal(t, "a", req.Method)
}

func TestWSClientLimitsShortConnections(t *testing.T) {
	addr, conns := connServer(t)
	c, err := NewWS(addr, "/websocket", MaxReconnectAttempts(0))
	require.NoError(t, err)
	require.NoError(t, c.Start())
	defer c.Stop() //nolint:errcheck // ignore for tests

	resetConn(t, nextConn(t, conns))
	resetConn(t, nextConn(t, conns))
	select {
	case <-c.Quit():
	case <-time.After(wsCallTimeout):
		t.Fatal("client did not give up")
	}
	require.Empty(t, conns)
}

func TestWSClientLongConnectionResetsAttempts(t *testing.T) {
	addr, conns := connServer(t)
	c, err := NewWS(addr, "/websocket", MaxReconnectAttempts(0))
	require.NoError(t, err)
	lost := errors.New("connection lost")

	c.reconnectAttempt, c.dialedAt = 1, time.Now()
	require.ErrorIs(t, c.reconnect(lost), lost)

	c.dialedAt = time.Now().Add(-minConnectionTime)
	require.NoError(t, c.reconnect(lost))
	defer c.conn.Close()
	nextConn(t, conns)
	require.Equal(t, 1, c.reconnectAttempt)
}

func TestWSClientStopsDuringReconnect(t *testing.T) {
	t.Run("backoff", func(t *testing.T) {
		addr, conns := connServer(t)
		c, err := NewWS(addr, "/websocket")
		require.NoError(t, err)
		require.NoError(t, c.Start())
		resetConn(t, nextConn(t, conns))
		require.Eventually(t, c.IsReconnecting, wsCallTimeout, time.Millisecond)
		require.NoError(t, c.Stop())
		// The first backoff takes at least a second.
		require.Eventually(t, func() bool { return !c.IsReconnecting() }, 500*time.Millisecond, time.Millisecond)

		ctx, cancel := context.WithTimeout(t.Context(), wsCallTimeout)
		defer cancel()
		require.ErrorIs(t, c.Call(ctx, "a", nil), service.ErrAlreadyStopped)
		require.Empty(t, conns)
	})

	t.Run("dial", func(t *testing.T) {
		addr, conns := connServer(t)
		reconnected := make(chan struct{}, 1)
		c, err := NewWS(addr, "/websocket", OnReconnect(func() { reconnected <- struct{}{} }))
		require.NoError(t, err)
		dial, dials := c.Dialer, 0
		c.Dialer = func(network, addr string) (net.Conn, error) {
			if dials++; dials == 2 {
				if err := c.Stop(); err != nil {
					t.Error(err)
				}
			}
			return dial(network, addr)
		}
		require.NoError(t, c.Start())
		resetConn(t, nextConn(t, conns))
		requireClosed(t, nextConn(t, conns))
		select {
		case <-reconnected:
			t.Fatal("stopped client ran the reconnect callback")
		case <-time.After(200 * time.Millisecond):
		}
	})

	t.Run("start of the routines", func(t *testing.T) {
		addr, conns := connServer(t)
		c, err := NewWS(addr, "/websocket")
		require.NoError(t, err)
		require.NoError(t, c.Start())
		nextConn(t, conns)
		require.NoError(t, c.Stop())
		require.NoError(t, c.dial(nil))
		quit := c.readRoutineQuit
		c.startReadWriteRoutines()
		require.Equal(t, quit, c.readRoutineQuit, "the stopped client started routines")
		requireClosed(t, nextConn(t, conns))
	})
}

func requireClosed(t *testing.T, conn *websocket.Conn) {
	t.Helper()
	require.NoError(t, conn.SetReadDeadline(time.Now().Add(wsCallTimeout)))
	_, _, err := conn.ReadMessage()
	require.Error(t, err)
	require.NotErrorIs(t, err, os.ErrDeadlineExceeded)
}

func TestWSClientReadErrorsWithoutReconnect(t *testing.T) {
	expectNoReconnect := func(t *testing.T, c *WSClient, conns chan *websocket.Conn) {
		t.Helper()
		require.Never(t, func() bool { return c.IsReconnecting() || len(conns) > 0 },
			200*time.Millisecond, time.Millisecond)
	}
	start := func(t *testing.T, options ...func(*WSClient)) (*WSClient, *websocket.Conn, chan *websocket.Conn) {
		addr, conns := connServer(t)
		c, err := NewWS(addr, "/websocket", options...)
		require.NoError(t, err)
		require.NoError(t, c.Start())
		return c, nextConn(t, conns), conns
	}

	t.Run("normal close", func(t *testing.T) {
		c, conn, conns := start(t)
		defer c.Stop() //nolint:errcheck // ignore for tests
		require.NoError(t, conn.WriteMessage(websocket.CloseMessage,
			websocket.FormatCloseMessage(websocket.CloseNormalClosure, "")))
		expectNoReconnect(t, c, conns)
	})

	t.Run("stopping client", func(t *testing.T) {
		// The reconnect request and Quit race, so stop several clients.
		for range 20 {
			c, _, conns := start(t)
			require.NoError(t, c.Stop())
			require.Empty(t, c.reconnectAfter)
			require.False(t, c.IsReconnecting())
			require.Empty(t, conns)
		}
	})

	t.Run("reconnect disabled", func(t *testing.T) {
		c, conn, conns := start(t, DisableReconnect())
		resetConn(t, conn)
		select {
		case <-c.Quit():
		case <-time.After(wsCallTimeout):
			t.Fatal("client did not stop after the reset")
		}
		expectNoReconnect(t, c, conns)
	})
}

func TestWSClientReconnectsAfterWriteFailure(t *testing.T) {
	var wg sync.WaitGroup

	// start server
	h := &myHandler{}
	s := httptest.NewServer(h)

	c := startClient(t, "//"+s.Listener.Addr().String())
	defer c.Stop() //nolint:errcheck // ignore for tests

	wg.Add(2)
	go callWgDoneOnResult(t, c, &wg)

	// hacky way to abort the connection before write
	if err := c.conn.Close(); err != nil {
		t.Error(err)
	}

	// results in WS write error, the client should resend on reconnect
	call(t, "a", c)

	// expect to reconnect almost immediately
	time.Sleep(10 * time.Millisecond)

	// should succeed
	call(t, "b", c)

	wg.Wait()
}

func TestWSClientReconnectFailure(t *testing.T) {
	// start server
	h := &myHandler{}
	s := httptest.NewServer(h)

	c, err := NewWS("//"+s.Listener.Addr().String(), "/websocket")
	require.NoError(t, err)
	dial := c.Dialer
	redialFailed := make(chan struct{}, 1)
	c.Dialer = func(network, addr string) (net.Conn, error) {
		conn, err := dial(network, addr)
		if err != nil {
			select {
			case redialFailed <- struct{}{}:
			default:
			}
		}
		return conn, err
	}
	require.NoError(t, c.Start())
	defer c.Stop() //nolint:errcheck // ignore for tests

	go func() {
		for {
			select {
			case <-c.ResponsesCh:
			case <-c.Quit():
				return
			}
		}
	}()

	// hacky way to abort the connection
	if err := c.conn.Close(); err != nil {
		t.Error(err)
	}
	s.Close()

	// results in WS read error
	require.Eventually(t, c.IsReconnecting, wsCallTimeout, time.Millisecond)

	done := make(chan struct{})
	go func() {
		// client should block on this until it stops at the end of the test
		_ = c.Call(context.Background(), "b", nil)
		close(done)
	}()

	// test that client blocks on the send, also after a failed redial
	select {
	case <-done:
		t.Fatal("client should block on calling 'b' during reconnect")
	case <-redialFailed:
	case <-time.After(wsCallTimeout):
		t.Fatal("client should redial")
	}
	select {
	case <-done:
		t.Fatal("client should block on calling 'b' after a failed redial")
	case <-time.After(200 * time.Millisecond):
	}
}

func TestNotBlockingOnStop(t *testing.T) {
	timeout := 2 * time.Second
	s := httptest.NewServer(&myHandler{})
	c := startClient(t, "//"+s.Listener.Addr().String())
	c.Call(context.Background(), "a", make(map[string]interface{})) //nolint:errcheck // ignore for tests
	// Let the readRoutine get around to blocking
	time.Sleep(time.Second)
	passCh := make(chan struct{})
	go func() {
		// Unless we have a non-blocking write to ResponsesCh from readRoutine
		// this blocks forever ont the waitgroup
		err := c.Stop()
		require.NoError(t, err)
		passCh <- struct{}{}
	}()
	select {
	case <-passCh:
		// Pass
	case <-time.After(timeout):
		t.Fatalf("WSClient did failed to stop within %v seconds - is one of the read/write routines blocking?",
			timeout.Seconds())
	}
}

func startClient(t *testing.T, addr string) *WSClient {
	c, err := NewWS(addr, "/websocket")
	require.Nil(t, err)
	err = c.Start()
	require.Nil(t, err)
	c.SetLogger(log.TestingLogger())
	return c
}

func call(t *testing.T, method string, c *WSClient) {
	err := c.Call(context.Background(), method, make(map[string]interface{}))
	require.NoError(t, err)
}

func callWgDoneOnResult(t *testing.T, c *WSClient, wg *sync.WaitGroup) {
	for {
		select {
		case resp := <-c.ResponsesCh:
			if resp.Error != nil {
				t.Errorf("unexpected error: %v", resp.Error)
				return
			}
			if resp.Result != nil {
				wg.Done()
			}
		case <-c.Quit():
			return
		}
	}
}
