// Copyright (c) 2023-2024 Nibi, Inc.
package jsonrpc

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/gorilla/mux"
	"github.com/gorilla/websocket"
	pkgerrors "github.com/pkg/errors"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/eth/filters"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	rpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/jsonrpc/client"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/app/server/config"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/evm/rpc/pubsub"
)

type WebsocketsServer interface {
	Start()
	Close(context.Context) error
}

type SubscriptionResponseJSON struct {
	Jsonrpc string  `json:"jsonrpc"`
	Result  any     `json:"result"`
	ID      float64 `json:"id"`
}

type SubscriptionNotification struct {
	Jsonrpc string              `json:"jsonrpc"`
	Method  string              `json:"method"`
	Params  *SubscriptionResult `json:"params"`
}

type SubscriptionResult struct {
	Subscription gethrpc.ID `json:"subscription"`
	Result       any        `json:"result"`
}

type ErrorResponseJSON struct {
	Jsonrpc string            `json:"jsonrpc"`
	Error   *ErrorMessageJSON `json:"error"`
	ID      *big.Int          `json:"id"`
}

type ErrorMessageJSON struct {
	Code    *big.Int `json:"code"`
	Message string   `json:"message"`
}

type websocketsServer struct {
	rpcAddr    string // listen address of rest-server
	wsAddr     string // listen address of ws server
	certFile   string
	keyFile    string
	api        *pubSubAPI
	logger     log.Logger
	recorder   *rpcmetrics.Recorder
	lifecycle  context.Context
	cancel     context.CancelFunc
	httpClient *http.Client
	batchLimit int
	server     *http.Server
	sessionMu  sync.Mutex
	sessions   sync.WaitGroup
	closing    bool
}

func NewWebsocketsServer(
	clientCtx client.Context,
	logger log.Logger,
	tmWSClient *rpcclient.WSClient,
	cfg *config.Config,
	recorder *rpcmetrics.Recorder,
) WebsocketsServer {
	logger = logger.With("api", "websocket-server")
	_, port, _ := net.SplitHostPort(cfg.JSONRPC.Address) // #nosec G703
	forwardTimeout := cfg.JSONRPC.HTTPTimeout
	if forwardTimeout <= 0 {
		forwardTimeout = config.DefaultHTTPTimeout
	}

	lifecycle, cancel := context.WithCancel(context.Background())
	return &websocketsServer{
		rpcAddr:    "localhost:" + port, // FIXME: this shouldn't be hardcoded to localhost
		wsAddr:     cfg.JSONRPC.WsAddress,
		certFile:   cfg.TLS.CertificatePath,
		keyFile:    cfg.TLS.KeyPath,
		api:        newPubSubAPI(clientCtx, logger, tmWSClient),
		logger:     logger,
		recorder:   recorder,
		lifecycle:  lifecycle,
		cancel:     cancel,
		httpClient: &http.Client{Timeout: forwardTimeout},
		batchLimit: cfg.JSONRPC.BatchItemLimit(),
	}
}

func (s *websocketsServer) Start() {
	ws := mux.NewRouter()
	ws.Handle("/", s)
	s.server = &http.Server{Addr: s.wsAddr, Handler: ws}

	go func() {
		var err error
		if s.certFile == "" || s.keyFile == "" {
			//#nosec G114 -- http functions have no support for timeouts
			err = s.server.ListenAndServe()
		} else {
			//#nosec G114 -- http functions have no support for timeouts
			err = s.server.ListenAndServeTLS(s.certFile, s.keyFile)
		}

		if err != nil {
			if err == http.ErrServerClosed {
				return
			}

			s.logger.Error("failed to start HTTP server for WS", "error", err.Error())
		}
	}()
}

func (s *websocketsServer) Close(ctx context.Context) error {
	s.sessionMu.Lock()
	s.closing = true
	s.sessionMu.Unlock()
	s.cancel()
	err := s.server.Close()
	done := make(chan struct{})
	go func() { s.sessions.Wait(); close(done) }()
	select {
	case <-done:
		return err
	case <-ctx.Done():
		return errors.Join(err, ctx.Err())
	}
}

func (s *websocketsServer) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.sessionMu.Lock()
	if s.closing {
		s.sessionMu.Unlock()
		http.Error(w, "WebSocket server is shutting down", http.StatusServiceUnavailable)
		return
	}
	s.sessions.Add(1)
	s.sessionMu.Unlock()
	defer s.sessions.Done()

	upgrader := websocket.Upgrader{
		CheckOrigin: func(r *http.Request) bool {
			return true
		},
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		s.recorder.RejectedUpgrade("evm_ws")
		s.logger.Debug("websocket upgrade failed", "error", err.Error())
		return
	}
	conn.SetReadLimit(config.DefaultJSONRPCHTTPBodyLimit)

	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stopClose := context.AfterFunc(s.lifecycle, func() {
		cancel()
		_ = conn.Close()
	})
	defer stopClose()
	defer conn.Close()
	finish := s.recorder.WebSocket("evm_ws")
	reason := "stopped"
	defer func() {
		if s.lifecycle.Err() != nil {
			reason = "shutdown"
		}
		finish(reason)
	}()
	reason = s.readLoop(ctx, &wsConn{
		mux:      new(sync.Mutex),
		conn:     conn,
		recorder: s.recorder,
	})
}

func (s *websocketsServer) sendErrResponse(wsConn *wsConn, msg string) {
	res := &ErrorResponseJSON{
		Jsonrpc: "2.0",
		Error: &ErrorMessageJSON{
			Code:    big.NewInt(-32600),
			Message: msg,
		},
		ID: nil,
	}

	_ = wsConn.WriteJSON(res) // #nosec G703
}

type wsConn struct {
	conn        *websocket.Conn
	mux         *sync.Mutex
	writeFailed atomic.Bool
	recorder    *rpcmetrics.Recorder
}

func (w *wsConn) WriteJSON(v any) error {
	w.mux.Lock()
	defer w.mux.Unlock()

	err := w.conn.WriteJSON(v)
	if err != nil {
		w.writeFailed.Store(true)
		_ = w.conn.Close()
	}
	return err
}

func (w *wsConn) Close() error {
	w.mux.Lock()
	defer w.mux.Unlock()

	return w.conn.Close()
}

func (w *wsConn) ReadMessage() (messageType int, p []byte, err error) {
	// not protected by write mutex

	return w.conn.ReadMessage()
}

// runSubscription shares cleanup between the delivery worker and the connection.
func (w *wsConn) runSubscription(unsubscribe pubsub.UnsubscribeFunc, deliver func(done <-chan struct{})) pubsub.UnsubscribeFunc {
	done := make(chan struct{})
	w.recorder.Subscription("evm_ws", "subscribe", "ok", 1)
	stop := sync.OnceFunc(func() {
		unsubscribe()
		close(done)
		w.recorder.Subscription("evm_ws", "", "", -1)
	})
	go func() {
		defer stop()
		deliver(done)
	}()
	return stop
}

func (s *websocketsServer) readLoop(ctx context.Context, wsConn *wsConn) string {
	// subscriptions of current connection
	subscriptions := make(map[gethrpc.ID]pubsub.UnsubscribeFunc)
	defer func() {
		// cancel all subscriptions when connection closed
		for _, unsubFn := range subscriptions {
			unsubFn()
		}
	}()

	for {
		_, mb, err := wsConn.ReadMessage()
		if err != nil {
			_ = wsConn.Close() // #nosec G703
			s.logger.Debug("read message error, breaking read loop", "error", err.Error())
			if wsConn.writeFailed.Load() {
				return "write_error"
			}
			return rpcmetrics.ReadCloseReason(err)
		}

		if isBatch(mb) {
			s.forwardAndRespond(ctx, wsConn, mb)
			continue
		}

		var msg map[string]any
		if err = json.Unmarshal(mb, &msg); err != nil {
			s.sendErrResponse(wsConn, err.Error())
			continue
		}

		// check if method == eth_subscribe or eth_unsubscribe
		method, _ := msg["method"].(string)
		if method != "eth_subscribe" && method != "eth_unsubscribe" {
			s.forwardAndRespond(ctx, wsConn, mb)
			continue
		}

		var connID float64
		switch id := msg["id"].(type) {
		case string:
			connID, err = strconv.ParseFloat(id, 64)
		case float64:
			connID = id
		default:
			err = fmt.Errorf("unknown type")
		}
		if err != nil {
			s.sendErrResponse(
				wsConn,
				fmt.Errorf("invalid type for connection ID: %T", msg["id"]).Error(),
			)
			continue
		}

		switch method {
		case "eth_subscribe":
			params, ok := s.getParamsAndCheckValid(msg, wsConn)
			if !ok {
				s.recorder.Subscription("evm_ws", "subscribe", "rejected", 0)
				continue
			}

			subID := gethrpc.NewID()
			unsubFn, err := s.api.subscribe(wsConn, subID, params)
			if err != nil {
				s.recorder.Subscription("evm_ws", "subscribe", "rejected", 0)
				s.sendErrResponse(wsConn, err.Error())
				continue
			}
			subscriptions[subID] = unsubFn

			res := &SubscriptionResponseJSON{
				Jsonrpc: "2.0",
				ID:      connID,
				Result:  subID,
			}

			if err := wsConn.WriteJSON(res); err != nil {
				return "write_error"
			}
		case "eth_unsubscribe":
			params, ok := s.getParamsAndCheckValid(msg, wsConn)
			if !ok {
				s.recorder.Subscription("evm_ws", "unsubscribe", "rejected", 0)
				continue
			}

			id, ok := params[0].(string)
			if !ok {
				s.recorder.Subscription("evm_ws", "unsubscribe", "rejected", 0)
				s.sendErrResponse(wsConn, "invalid parameters")
				continue
			}

			subID := gethrpc.ID(id)
			unsubFn, ok := subscriptions[subID]
			if ok {
				delete(subscriptions, subID)
				unsubFn()
				s.recorder.Subscription("evm_ws", "unsubscribe", "ok", 0)
			} else {
				s.recorder.Subscription("evm_ws", "unsubscribe", "not_found", 0)
			}

			res := &SubscriptionResponseJSON{
				Jsonrpc: "2.0",
				ID:      connID,
				Result:  ok,
			}

			if err := wsConn.WriteJSON(res); err != nil {
				return "write_error"
			}
		}
	}
}

// getParamsAndCheckValid sends an error response if params are invalid.
func (s *websocketsServer) getParamsAndCheckValid(msg map[string]any, wsConn *wsConn) ([]any, bool) {
	params, ok := msg["params"].([]any)
	if !ok {
		s.sendErrResponse(wsConn, "invalid parameters")
		return nil, false
	}

	if len(params) == 0 {
		s.sendErrResponse(wsConn, "empty parameters")
		return nil, false
	}

	return params, true
}

func (s *websocketsServer) forwardAndRespond(ctx context.Context, wsConn *wsConn, mb []byte) {
	response, err := s.forwardRPC(ctx, mb)
	if err != nil {
		message := "RPC forwarding failed"
		if errors.Is(err, context.DeadlineExceeded) {
			message = "RPC forwarding timed out"
		}
		s.logger.Debug(message, "error", err.Error())
		if response := forwardingError(mb, message, s.batchLimit); response != nil {
			_ = wsConn.WriteJSON(response)
		}
		return
	}
	if len(response) != 0 {
		_ = wsConn.WriteJSON(response)
	}
}

type forwardingErrorResponse struct {
	JSONRPC string           `json:"jsonrpc"`
	ID      json.RawMessage  `json:"id"`
	Error   ErrorMessageJSON `json:"error"`
}

// forwardingError keeps original IDs when the upstream HTTP request has no reply.
func forwardingError(input []byte, message string, batchLimit int) any {
	invalidRequest := func(message string) *forwardingErrorResponse {
		return &forwardingErrorResponse{JSONRPC: "2.0", Error: ErrorMessageJSON{Code: big.NewInt(-32600), Message: message}}
	}
	itemError := func(item json.RawMessage) *forwardingErrorResponse {
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			Method  string          `json:"method"`
			ID      json.RawMessage `json:"id"`
		}
		if err := json.Unmarshal(item, &req); err != nil || req.JSONRPC != "2.0" || req.Method == "" ||
			(len(req.ID) != 0 && strings.ContainsAny(string(req.ID[:1]), "[{tf")) {
			return invalidRequest("Invalid request")
		}
		if req.ID == nil {
			return nil
		}
		return &forwardingErrorResponse{JSONRPC: "2.0", ID: req.ID, Error: ErrorMessageJSON{Code: big.NewInt(-32000), Message: message}}
	}
	if !isBatch(input) {
		if res := itemError(input); res != nil {
			return res
		}
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(input))
	if _, err := decoder.Token(); err != nil || !decoder.More() {
		return invalidRequest("Invalid request")
	}
	var responses []*forwardingErrorResponse
	for count := 0; decoder.More(); count++ {
		if count >= batchLimit {
			return invalidRequest("Batch too large")
		}
		var item json.RawMessage
		if err := decoder.Decode(&item); err != nil {
			return invalidRequest("Invalid request")
		}
		if res := itemError(item); res != nil {
			responses = append(responses, res)
		}
	}
	if _, err := decoder.Token(); err != nil {
		return invalidRequest("Invalid request")
	}
	if len(responses) == 0 {
		return nil
	}
	return responses
}

func (s *websocketsServer) forwardRPC(ctx context.Context, mb []byte) (json.RawMessage, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+s.rpcAddr, bytes.NewReader(mb))
	if err != nil {
		return nil, pkgerrors.Wrap(err, "Could not build request")
	}

	req.Header.Set("Content-Type", "application/json")
	resp, err := s.httpClient.Do(req)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "Could not perform request")
	}

	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, pkgerrors.Wrap(err, "could not read body from response")
	}

	if len(body) == 0 && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return nil, nil
	}
	if !json.Valid(body) {
		return nil, fmt.Errorf("invalid JSON-RPC response (HTTP %d)", resp.StatusCode)
	}
	return json.RawMessage(body), nil
}

// pubSubAPI is the eth_ prefixed set of APIs in the Web3 JSON-RPC spec
type pubSubAPI struct {
	events    *EventSubscriber
	logger    log.Logger
	clientCtx client.Context
}

// newPubSubAPI creates an instance of the ethereum PubSub API.
func newPubSubAPI(clientCtx client.Context, logger log.Logger, tmWSClient *rpcclient.WSClient) *pubSubAPI {
	logger = logger.With("module", "websocket-client")
	return &pubSubAPI{
		events:    NewEventSubscriber(logger, tmWSClient),
		logger:    logger,
		clientCtx: clientCtx,
	}
}

func (api *pubSubAPI) subscribe(wsConn *wsConn, subID gethrpc.ID, params []any) (pubsub.UnsubscribeFunc, error) {
	method, ok := params[0].(string)
	if !ok {
		return nil, pkgerrors.New("invalid parameters")
	}

	switch method {
	case "newHeads":
		// TODO: handle extra params
		return api.subscribeNewHeads(wsConn, subID)
	case "logs":
		if len(params) > 1 {
			return api.subscribeLogs(wsConn, subID, params[1])
		}
		return api.subscribeLogs(wsConn, subID, nil)
	case "newPendingTransactions":
		return api.subscribePendingTransactions(wsConn, subID)
	case "syncing":
		return api.subscribeSyncing(wsConn, subID)
	default:
		return nil, pkgerrors.Errorf("unsupported method %s", method)
	}
}

func (api *pubSubAPI) subscribeNewHeads(wsConn *wsConn, subID gethrpc.ID) (pubsub.UnsubscribeFunc, error) {
	sub, unsubFn, err := api.events.SubscribeNewHeads()
	if err != nil {
		return nil, pkgerrors.Wrap(err, "error creating block filter")
	}

	// TODO: use events
	// Wallet zero-fee hint compatibility: https://github.com/NibiruChain/nibiru/pull/2601
	//
	// Previous behavior used geth's initial base fee:
	//
	//   baseFeeWeiPerGas := big.NewInt(params.InitialBaseFee)
	//
	// WebSocket newHeads is a wallet-facing fee-hint surface just like HTTP block
	// responses, so it should report the same zero base fee.
	baseFeeWeiPerGas := evm.WalletZeroBaseFeeWei()

	return wsConn.runSubscription(unsubFn, func(done <-chan struct{}) {
		headersCh := sub.EventCh
		errCh := sub.Error()
		for {
			select {
			case <-done:
				return
			case event, ok := <-headersCh:
				if !ok {
					return
				}

				data, ok := event.Data.(cmttypes.EventDataNewBlockHeader)
				if !ok {
					api.logger.Debug("event data type mismatch", "type", fmt.Sprintf("%T", event.Data))
					continue
				}

				header := rpc.EthHeaderFromTendermint(data.Header, gethcore.Bloom{}, baseFeeWeiPerGas)

				// write to ws conn
				res := &SubscriptionNotification{
					Jsonrpc: "2.0",
					Method:  "eth_subscription",
					Params: &SubscriptionResult{
						Subscription: subID,
						Result:       header,
					},
				}

				err = wsConn.WriteJSON(res)
				if err != nil {
					api.logger.Error("error writing header, will drop peer", "error", err.Error())

					try(func() {
						if err != websocket.ErrCloseSent {
							_ = wsConn.Close() // #nosec G703
						}
					}, api.logger, "closing websocket peer sub")
				}
			case err, ok := <-errCh:
				if !ok {
					return
				}
				api.logger.Debug("dropping NewHeads WebSocket subscription", "subscription-id", subID, "error", err.Error())
			}
		}
	}), nil
}

func try(fn func(), l log.Logger, desc string) {
	defer func() {
		if x := recover(); x != nil {
			if err, ok := x.(error); ok {
				// debug.PrintStack()
				l.Debug("panic during "+desc, "error", err.Error())
				return
			}

			l.Debug(fmt.Sprintf("panic during %s: %+v", desc, x))
			return
		}
	}()

	fn()
}

func (api *pubSubAPI) subscribeLogs(wsConn *wsConn, subID gethrpc.ID, extra any) (pubsub.UnsubscribeFunc, error) {
	crit := filters.FilterCriteria{}

	if extra != nil {
		params, ok := extra.(map[string]any)
		if !ok {
			err := pkgerrors.New("invalid criteria")
			api.logger.Debug("invalid criteria", "type", fmt.Sprintf("%T", extra))
			return nil, err
		}

		if params["address"] != nil {
			address, isString := params["address"].(string)
			addresses, isSlice := params["address"].([]any)
			if !isString && !isSlice {
				err := pkgerrors.New("invalid addresses; must be address or array of addresses")
				api.logger.Debug("invalid addresses", "type", fmt.Sprintf("%T", params["address"]))
				return nil, err
			}

			if ok {
				crit.Addresses = []common.Address{common.HexToAddress(address)}
			}

			if isSlice {
				crit.Addresses = []common.Address{}
				for _, addr := range addresses {
					address, ok := addr.(string)
					if !ok {
						err := pkgerrors.New("invalid address")
						api.logger.Debug("invalid address", "type", fmt.Sprintf("%T", addr))
						return nil, err
					}

					crit.Addresses = append(crit.Addresses, common.HexToAddress(address))
				}
			}
		}

		if params["topics"] != nil {
			topics, ok := params["topics"].([]any)
			if !ok {
				err := pkgerrors.Errorf("invalid topics: %s", topics)
				api.logger.Error("invalid topics", "type", fmt.Sprintf("%T", topics))
				return nil, err
			}

			crit.Topics = make([][]common.Hash, len(topics))

			addCritTopic := func(topicIdx int, topic any) error {
				tstr, ok := topic.(string)
				if !ok {
					err := pkgerrors.Errorf("invalid topic: %s", topic)
					api.logger.Error("invalid topic", "type", fmt.Sprintf("%T", topic))
					return err
				}

				crit.Topics[topicIdx] = []common.Hash{common.HexToHash(tstr)}
				return nil
			}

			for topicIdx, subtopics := range topics {
				if subtopics == nil {
					continue
				}

				// in case we don't have list, but a single topic value
				if topic, ok := subtopics.(string); ok {
					if err := addCritTopic(topicIdx, topic); err != nil {
						return nil, err
					}

					continue
				}

				// in case we actually have a list of subtopics
				subtopicsList, ok := subtopics.([]any)
				if !ok {
					err := pkgerrors.New("invalid subtopics")
					api.logger.Error("invalid subtopic", "type", fmt.Sprintf("%T", subtopics))
					return nil, err
				}

				subtopicsCollect := make([]common.Hash, len(subtopicsList))
				for idx, subtopic := range subtopicsList {
					tstr, ok := subtopic.(string)
					if !ok {
						err := pkgerrors.Errorf("invalid subtopic: %s", subtopic)
						api.logger.Error("invalid subtopic", "type", fmt.Sprintf("%T", subtopic))
						return nil, err
					}

					subtopicsCollect[idx] = common.HexToHash(tstr)
				}

				crit.Topics[topicIdx] = subtopicsCollect
			}
		}
	}

	sub, unsubFn, err := api.events.SubscribeLogs(crit)
	if err != nil {
		api.logger.Error("failed to subscribe logs", "error", err.Error())
		return nil, err
	}

	return wsConn.runSubscription(unsubFn, func(done <-chan struct{}) {
		ch := sub.EventCh
		errCh := sub.Error()
		for {
			select {
			case <-done:
				return
			case event, ok := <-ch:
				if !ok {
					return
				}

				dataTx, ok := event.Data.(cmttypes.EventDataTx)
				if !ok {
					api.logger.Debug("event data type mismatch", "type", fmt.Sprintf("%T", event.Data))
					continue
				}

				txResponse, err := evm.DecodeTxResponse(dataTx.Result.Data)
				if err != nil {
					api.logger.Error("failed to decode tx response", "error", err.Error())
					return
				}

				logs := FilterLogs(evm.LogsToEthereum(txResponse.Logs), crit.FromBlock, crit.ToBlock, crit.Addresses, crit.Topics)
				if len(logs) == 0 {
					continue
				}

				for _, ethLog := range logs {
					res := &SubscriptionNotification{
						Jsonrpc: "2.0",
						Method:  "eth_subscription",
						Params: &SubscriptionResult{
							Subscription: subID,
							Result:       ethLog,
						},
					}

					err = wsConn.WriteJSON(res)
					if err != nil {
						try(func() {
							if err != websocket.ErrCloseSent {
								_ = wsConn.Close() // #nosec G703
							}
						}, api.logger, "closing websocket peer sub")
					}
				}
			case err, ok := <-errCh:
				if !ok {
					return
				}
				api.logger.Debug("dropping Logs WebSocket subscription", "subscription-id", subID, "error", err.Error())
			}
		}
	}), nil
}

func (api *pubSubAPI) subscribePendingTransactions(wsConn *wsConn, subID gethrpc.ID) (pubsub.UnsubscribeFunc, error) {
	sub, unsubFn, err := api.events.SubscribePendingTxs()
	if err != nil {
		return nil, pkgerrors.Wrap(err, "error creating block filter: %s")
	}

	return wsConn.runSubscription(unsubFn, func(done <-chan struct{}) {
		txsCh := sub.EventCh
		errCh := sub.Error()
		for {
			select {
			case <-done:
				return
			case ev, ok := <-txsCh:
				if !ok {
					return
				}
				data, ok := ev.Data.(cmttypes.EventDataTx)
				if !ok {
					api.logger.Debug("event data type mismatch", "type", fmt.Sprintf("%T", ev.Data))
					continue
				}

				ethTxs, err := rpc.RawTxToEthTx(api.clientCtx, data.Tx)
				if err != nil {
					// not ethereum tx
					continue
				}

				for _, ethTx := range ethTxs {
					// write to ws conn
					res := &SubscriptionNotification{
						Jsonrpc: "2.0",
						Method:  "eth_subscription",
						Params: &SubscriptionResult{
							Subscription: subID,
							Result:       ethTx.Hash,
						},
					}

					err = wsConn.WriteJSON(res)
					if err != nil {
						api.logger.Debug("error writing header, will drop peer", "error", err.Error())

						try(func() {
							if err != websocket.ErrCloseSent {
								_ = wsConn.Close() // #nosec G703
							}
						}, api.logger, "closing websocket peer sub")
					}
				}
			case err, ok := <-errCh:
				if !ok {
					return
				}
				api.logger.Debug("dropping PendingTransactions WebSocket subscription", subID, "error", err.Error())
			}
		}
	}), nil
}

func (api *pubSubAPI) subscribeSyncing(_ *wsConn, _ gethrpc.ID) (pubsub.UnsubscribeFunc, error) {
	return nil, pkgerrors.New("syncing subscription is not implemented")
}

// copy from github.com/ethereum/go-ethereum/rpc/json.go
// isBatch returns true when the first non-whitespace characters is '['
func isBatch(raw []byte) bool {
	for _, c := range raw {
		// skip insignificant whitespace (http://www.ietf.org/rfc/rfc4627.txt)
		if c == 0x20 || c == 0x09 || c == 0x0a || c == 0x0d {
			continue
		}
		return c == '['
	}
	return false
}
