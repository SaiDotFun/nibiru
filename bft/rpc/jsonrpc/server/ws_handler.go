package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"reflect"
	"runtime/debug"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/gorilla/websocket"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	"github.com/NibiruChain/nibiru/v2/bft/libs/service"
	types "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/types"
)

// WebSocket handler

const (
	defaultWSWriteChanCapacity = 100
	defaultWSWriteWait         = 10 * time.Second
	defaultWSReadWait          = 30 * time.Second
	defaultWSPingPeriod        = (defaultWSReadWait * 9) / 10
)

// WebsocketManager provides a WS handler for incoming connections and passes a
// map of functions along with any additional params to new connections.
// NOTE: The websocket path is defined externally, e.g. in node/node.go
type WebsocketManager struct {
	websocket.Upgrader

	funcMap       map[string]*RPCFunc
	logger        log.Logger
	wsConnOptions []func(*wsConnection)
	recorder      *rpcmetrics.Recorder
	observe       rpcmetrics.Observer
	shutdown      <-chan struct{}
}

// NewWebsocketManager returns a new WebsocketManager that passes a map of
// functions, connection options and logger to new WS connections.
func NewWebsocketManager(
	funcMap map[string]*RPCFunc,
	wsConnOptions ...func(*wsConnection),
) *WebsocketManager {
	return &WebsocketManager{
		funcMap: funcMap,
		Upgrader: websocket.Upgrader{
			CheckOrigin: func(r *http.Request) bool {
				// TODO ???
				//
				// The default behavior would be relevant to browser-based clients,
				// afaik. I suppose having a pass-through is a workaround for allowing
				// for more complex security schemes, shifting the burden of
				// AuthN/AuthZ outside the CometBFT RPC.
				// I can't think of other uses right now that would warrant a TODO
				// though. The real backstory of this TODO shall remain shrouded in
				// mystery
				return true
			},
		},
		logger:        log.NewNopLogger(),
		observe:       (*rpcmetrics.Recorder)(nil).Register("", nil),
		wsConnOptions: wsConnOptions,
	}
}

// SetLogger sets the logger.
func (wm *WebsocketManager) SetLogger(l log.Logger) {
	wm.logger = l
}

// SetMetrics attaches the node recorder before the manager serves traffic.
func (wm *WebsocketManager) SetMetrics(recorder *rpcmetrics.Recorder, shutdown <-chan struct{}) {
	wm.recorder = recorder
	wm.observe = recorder.Register("bft_ws", methodNames(wm.funcMap))
	wm.shutdown = shutdown
}

// WebsocketHandler upgrades the request/response (via http.Hijack) and starts
// the wsConnection.
func (wm *WebsocketManager) WebsocketHandler(w http.ResponseWriter, r *http.Request) {
	upgrader := wm.Upgrader
	upgrader.EnableCompression = upgrader.EnableCompression &&
		slices.ContainsFunc(r.Header.Values("Sec-WebSocket-Extensions"), supportsDeflateOffer)
	wsConn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		wm.recorder.RejectedUpgrade("bft_ws")
		wm.logger.Debug("Failed to upgrade connection", "err", err)
		return
	}
	defer func() {
		if err := wsConn.Close(); err != nil {
			wm.logger.Error("Failed to close connection", "err", err)
		}
	}()

	// register connection
	con := newWSConnection(wsConn, wm.funcMap, wm.wsConnOptions...)
	con.observe = wm.observe
	con.recorder = wm.recorder
	finish := wm.recorder.WebSocket("bft_ws")
	defer func() { finish(con.closeReason()) }()
	if wm.shutdown != nil {
		done := make(chan struct{})
		defer close(done)
		go func() {
			select {
			case <-wm.shutdown:
				con.setCloseReason("shutdown")
				_ = wsConn.Close()
			case <-done:
			}
		}()
	}
	con.SetLogger(wm.logger.With("remote", wsConn.RemoteAddr()))
	wm.logger.Debug("New websocket connection", "remote", con.remoteAddr)
	err = con.Start() // BLOCKING
	if err != nil {
		wm.logger.Error("Failed to start connection", "err", err)
		return
	}
	if err := con.Stop(); err != nil && !errors.Is(err, service.ErrAlreadyStopped) {
		wm.logger.Error("error while stopping connection", "error", err)
	}
}

func supportsDeflateOffer(offers string) bool {
	start := 0
	var quoted, escaped bool
	for i, char := range offers {
		if escaped {
			escaped = false
			continue
		}
		switch char {
		case '\\':
			escaped = quoted
		case '"':
			quoted = !quoted
		case ',':
			if !quoted {
				if acceptsDeflateParams(offers[start:i]) {
					return true
				}
				start = i + 1
			}
		}
	}
	return !quoted && acceptsDeflateParams(offers[start:])
}

func acceptsDeflateParams(offer string) bool {
	name, params, hasParams := strings.Cut(offer, ";")
	if strings.TrimSpace(name) != "permessage-deflate" {
		return false
	}
	if !hasParams {
		return true
	}

	// Gorilla always replies with both no-context-takeover parameters and no window-size parameters.
	seen := make(map[string]bool, 3)
	for param := range strings.SplitSeq(params, ";") {
		key, value, hasValue := strings.Cut(param, "=")
		key = strings.TrimSpace(key)
		if seen[key] {
			return false
		}
		seen[key] = true
		switch key {
		case "server_no_context_takeover", "client_no_context_takeover":
			if hasValue {
				return false
			}
		case "client_max_window_bits":
			if !hasValue {
				continue
			}
			switch unquoteWSParameter(strings.TrimSpace(value)) {
			case "8", "9", "10", "11", "12", "13", "14", "15":
			default:
				return false
			}
		default:
			return false
		}
	}
	return true
}

func unquoteWSParameter(value string) string {
	if len(value) < 2 || value[0] != '"' || value[len(value)-1] != '"' {
		return value
	}
	value = value[1 : len(value)-1]
	if !strings.ContainsRune(value, '\\') {
		return value
	}

	// A quoted-pair contributes the byte after the backslash.
	var decoded strings.Builder
	for i := 0; i < len(value); i++ {
		if value[i] == '\\' {
			i++
			if i == len(value) {
				return ""
			}
		}
		decoded.WriteByte(value[i])
	}
	return decoded.String()
}

// WebSocket connection

// A single websocket connection contains listener id, underlying ws
// connection, and the event switch for subscribing to events.
//
// In case of an error, the connection is stopped.
type wsConnection struct {
	service.BaseService

	remoteAddr string
	baseConn   *websocket.Conn
	// writeChan is never closed, to allow WriteRPCResponse() to fail.
	writeChan chan types.RPCResponse

	// chan, which is closed when/if readRoutine errors
	// used to abort writeRoutine
	readRoutineQuit chan struct{}

	funcMap map[string]*RPCFunc

	// write channel capacity
	writeChanCapacity int

	// each write times out after this.
	writeWait time.Duration

	// Connection times out if we haven't received *anything* in this long, not even pings.
	readWait time.Duration

	// Send pings to server with this period. Must be less than readWait, but greater than zero.
	pingPeriod time.Duration

	// Maximum message size.
	readLimit int64

	// callback which is called upon disconnect
	onDisconnect func(remoteAddr string)

	ctx       context.Context
	cancel    context.CancelFunc
	observe   rpcmetrics.Observer
	recorder  *rpcmetrics.Recorder
	endReason atomic.Pointer[string]
}

func (wsc *wsConnection) setCloseReason(reason string) {
	wsc.endReason.CompareAndSwap(nil, &reason)
}

func (wsc *wsConnection) closeReason() string {
	if reason := wsc.endReason.Load(); reason != nil {
		return *reason
	}
	return "stopped"
}

// TrackSubscription counts an active subscription owned by the connection.
func (wsc *wsConnection) TrackSubscription() func() {
	if wsc.recorder == nil {
		return func() {}
	}
	wsc.recorder.Subscription("bft_ws", "", "", 1)
	return func() { wsc.recorder.Subscription("bft_ws", "", "", -1) }
}

// NewWSConnection wraps websocket.Conn.
//
// See the commentary on the func(*wsConnection) functions for a detailed
// description of how to configure ping period and pong wait time. NOTE: if the
// write buffer is full, pongs may be dropped, which may cause clients to
// disconnect. see https://github.com/gorilla/websocket/issues/97
func newWSConnection(
	baseConn *websocket.Conn,
	funcMap map[string]*RPCFunc,
	options ...func(*wsConnection),
) *wsConnection {
	wsc := &wsConnection{
		remoteAddr:        baseConn.RemoteAddr().String(),
		baseConn:          baseConn,
		funcMap:           funcMap,
		writeWait:         defaultWSWriteWait,
		writeChanCapacity: defaultWSWriteChanCapacity,
		readWait:          defaultWSReadWait,
		pingPeriod:        defaultWSPingPeriod,
		readRoutineQuit:   make(chan struct{}),
		observe:           (*rpcmetrics.Recorder)(nil).Register("", nil),
	}
	for _, option := range options {
		option(wsc)
	}
	wsc.baseConn.SetReadLimit(wsc.readLimit)
	wsc.ctx, wsc.cancel = context.WithCancel(context.Background())
	wsc.BaseService = *service.NewBaseService(nil, "wsConnection", wsc)
	return wsc
}

// OnDisconnect sets a callback which is used upon disconnect - not
// Goroutine-safe. Nop by default.
func OnDisconnect(onDisconnect func(remoteAddr string)) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.onDisconnect = onDisconnect
	}
}

// WriteWait sets the amount of time to wait before a websocket write times out.
// It should only be used in the constructor - not Goroutine-safe.
func WriteWait(writeWait time.Duration) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.writeWait = writeWait
	}
}

// WriteChanCapacity sets the capacity of the websocket write channel.
// It should only be used in the constructor - not Goroutine-safe.
func WriteChanCapacity(cap int) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.writeChanCapacity = cap
	}
}

// ReadWait sets the amount of time to wait before a websocket read times out.
// It should only be used in the constructor - not Goroutine-safe.
func ReadWait(readWait time.Duration) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.readWait = readWait
	}
}

// PingPeriod sets the duration for sending websocket pings.
// It should only be used in the constructor - not Goroutine-safe.
func PingPeriod(pingPeriod time.Duration) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.pingPeriod = pingPeriod
	}
}

// ReadLimit sets the maximum wire and decoded sizes for a message.
// It should only be used in the constructor - not Goroutine-safe.
func ReadLimit(readLimit int64) func(*wsConnection) {
	return func(wsc *wsConnection) {
		wsc.readLimit = readLimit
	}
}

// OnStart implements service.Service by starting the read and write routines. It
// blocks until there's some error.
func (wsc *wsConnection) OnStart() error {
	wsc.writeChan = make(chan types.RPCResponse, wsc.writeChanCapacity)

	// Read subscriptions/unsubscriptions to events
	go wsc.readRoutine()
	// Write responses, BLOCKING.
	wsc.writeRoutine()

	return nil
}

// OnStop implements service.Service by unsubscribing remoteAddr from all
// subscriptions.
func (wsc *wsConnection) OnStop() {
	wsc.cancel()
	if wsc.onDisconnect != nil {
		wsc.onDisconnect(wsc.remoteAddr)
	}
}

// GetRemoteAddr returns the remote address of the underlying connection.
// It implements WSRPCConnection
func (wsc *wsConnection) GetRemoteAddr() string {
	return wsc.remoteAddr
}

// WriteRPCResponse pushes a response to the writeChan, and blocks until it is
// accepted.
// It implements WSRPCConnection. It is Goroutine-safe.
func (wsc *wsConnection) WriteRPCResponse(ctx context.Context, resp types.RPCResponse) error {
	select {
	case <-wsc.Quit():
		return errors.New("connection was stopped")
	case <-ctx.Done():
		return ctx.Err()
	case wsc.writeChan <- resp:
		return nil
	}
}

// TryWriteRPCResponse attempts to push a response to the writeChan, but does
// not block.
// It implements WSRPCConnection. It is Goroutine-safe
func (wsc *wsConnection) TryWriteRPCResponse(resp types.RPCResponse) bool {
	select {
	case <-wsc.Quit():
		return false
	case wsc.writeChan <- resp:
		return true
	default:
		return false
	}
}

// Context returns the connection's context.
// The context is canceled when the client's connection closes.
func (wsc *wsConnection) Context() context.Context {
	return wsc.ctx
}

func readWSRequest(r io.Reader, limit int64) (types.RPCRequest, error) {
	if limit > 0 {
		// Gorilla applies its read limit before decompression.
		r = http.MaxBytesReader(nil, io.NopCloser(r), limit)
	}
	var request types.RPCRequest
	if err := json.NewDecoder(r).Decode(&request); err != nil {
		return request, err
	}
	if limit > 0 {
		// Decode can succeed before the end of the WebSocket message.
		_, err := io.Copy(io.Discard, r)
		return request, err
	}
	return request, nil
}

// Read from the socket and subscribe to or unsubscribe from events
func (wsc *wsConnection) readRoutine() {
	// readRoutine will block until response is written or WS connection is closed
	writeCtx := context.Background()

	defer func() {
		if r := recover(); r != nil {
			err, ok := r.(error)
			if !ok {
				err = fmt.Errorf("WSJSONRPC: %v", r)
			}
			wsc.Logger.Error("Panic in WSJSONRPC handler", "err", err, "stack", string(debug.Stack()))
			if err := wsc.WriteRPCResponse(writeCtx, types.RPCInternalError(types.JSONRPCIntID(-1), err)); err != nil {
				wsc.Logger.Error("Error writing RPC response", "err", err)
			}
			go wsc.readRoutine()
		}
	}()

	wsc.baseConn.SetPongHandler(func(m string) error {
		return wsc.baseConn.SetReadDeadline(time.Now().Add(wsc.readWait))
	})

	for {
		select {
		case <-wsc.Quit():
			return
		default:
			// reset deadline for every type of message (control or data)
			if err := wsc.baseConn.SetReadDeadline(time.Now().Add(wsc.readWait)); err != nil {
				wsc.Logger.Error("failed to set read deadline", "err", err)
			}

			_, r, err := wsc.baseConn.NextReader()
			if err != nil {
				wsc.setCloseReason(rpcmetrics.ReadCloseReason(err))
				if websocket.IsCloseError(err, websocket.CloseNormalClosure) {
					wsc.Logger.Debug("Client closed the connection")
				} else {
					wsc.Logger.Debug("Failed to read request", "err", err)
				}
				if err := wsc.Stop(); err != nil && !errors.Is(err, service.ErrAlreadyStopped) {
					wsc.Logger.Error("Error closing websocket connection", "err", err)
				}
				close(wsc.readRoutineQuit)
				return
			}

			request, err := readWSRequest(r, wsc.readLimit)
			if err != nil {
				wsc.observe("", rpcmetrics.InvalidRequest, 0)
				if err := wsc.WriteRPCResponse(writeCtx,
					types.RPCParseError(fmt.Errorf("error unmarshaling request: %w", err))); err != nil {
					wsc.Logger.Error("Error writing RPC response", "err", err)
				}
				continue
			}

			// A Notification is a Request object without an "id" member.
			// The Server MUST NOT reply to a Notification, including those that are within a batch request.
			if request.ID == nil {
				wsc.Logger.Debug(
					"WSJSONRPC received a notification, skipping... (please send a non-empty ID if you want to call a method)",
					"req", request,
				)
				continue
			}

			// Now, fetch the RPCFunc and execute it.
			start := time.Now()
			rpcFunc := wsc.funcMap[request.Method]
			if rpcFunc == nil {
				wsc.observe(request.Method, rpcmetrics.MethodNotFound, time.Since(start))
				if err := wsc.WriteRPCResponse(writeCtx, types.RPCMethodNotFoundError(request.ID)); err != nil {
					wsc.Logger.Error("Error writing RPC response", "err", err)
				}
				continue
			}

			ctx := &types.Context{JSONReq: &request, WSConn: wsc}
			args := []reflect.Value{reflect.ValueOf(ctx)}
			if len(request.Params) > 0 || len(rpcFunc.argNames) > 0 {
				fnArgs, err := jsonParamsToArgs(rpcFunc, request.Params)
				if err != nil {
					wsc.observeRequest(request.Method, rpcmetrics.InvalidRequest, start)
					if err := wsc.WriteRPCResponse(writeCtx,
						types.RPCInternalError(request.ID, fmt.Errorf("error converting json params to arguments: %w", err)),
					); err != nil {
						wsc.Logger.Error("Error writing RPC response", "err", err)
					}
					continue
				}
				args = append(args, fnArgs...)
			}

			returns := rpcFunc.f.Call(args)

			// TODO: Need to encode args/returns to string if we want to log them
			wsc.Logger.Debug("WSJSONRPC", "method", request.Method)

			result, err := unreflectResult(returns)
			wsc.observeRequest(request.Method, rpcmetrics.ErrorOutcome(err), start)
			if err != nil {
				if err := wsc.WriteRPCResponse(writeCtx, types.RPCInternalError(request.ID, err)); err != nil {
					wsc.Logger.Error("Error writing RPC response", "err", err)
				}
				continue
			}

			if err := wsc.WriteRPCResponse(writeCtx, types.NewRPCSuccessResponse(request.ID, result)); err != nil {
				wsc.Logger.Error("Error writing RPC response", "err", err)
			}
		}
	}
}

func (wsc *wsConnection) observeRequest(method string, outcome rpcmetrics.Outcome, start time.Time) {
	wsc.observe(method, outcome, time.Since(start))
	switch method {
	case "subscribe", "unsubscribe", "unsubscribe_all":
		label := "ok"
		if outcome != rpcmetrics.OK {
			label = "rejected"
		}
		wsc.recorder.Subscription("bft_ws", method, label, 0)
	}
}

// receives on a write channel and writes out on the socket
func (wsc *wsConnection) writeRoutine() {
	pingTicker := time.NewTicker(wsc.pingPeriod)
	defer pingTicker.Stop()

	// https://github.com/gorilla/websocket/issues/97
	pongs := make(chan string, 1)
	wsc.baseConn.SetPingHandler(func(m string) error {
		select {
		case pongs <- m:
		default:
		}
		return nil
	})

	for {
		select {
		case <-wsc.Quit():
			return
		case <-wsc.readRoutineQuit: // error in readRoutine
			return
		case m := <-pongs:
			err := wsc.writeMessageWithDeadline(websocket.PongMessage, []byte(m))
			if err != nil {
				wsc.Logger.Info("Failed to write pong (client may disconnect)", "err", err)
			}
		case <-pingTicker.C:
			err := wsc.writeMessageWithDeadline(websocket.PingMessage, []byte{})
			if err != nil {
				wsc.setCloseReason("write_error")
				wsc.Logger.Debug("Failed to write ping", "err", err)
				return
			}
		case msg := <-wsc.writeChan:
			// Use json.MarshalIndent instead of Marshal for pretty output.
			// Pretty output not necessary, since most consumers of WS events are
			// automated processes, not humans.
			jsonBytes, err := json.Marshal(msg)
			if err != nil {
				wsc.Logger.Error("Failed to marshal RPCResponse to JSON", "err", err)
				continue
			}
			if err = wsc.writeMessageWithDeadline(websocket.TextMessage, jsonBytes); err != nil {
				wsc.setCloseReason("write_error")
				wsc.Logger.Debug("Failed to write response", "err", err)
				return
			}
		}
	}
}

// All writes to the websocket must (re)set the write deadline.
// If some writes don't set it while others do, they may timeout incorrectly
// (https://github.com/tendermint/tendermint/issues/553)
func (wsc *wsConnection) writeMessageWithDeadline(msgType int, msg []byte) error {
	if err := wsc.baseConn.SetWriteDeadline(time.Now().Add(wsc.writeWait)); err != nil {
		return err
	}
	return wsc.baseConn.WriteMessage(msgType, msg)
}
