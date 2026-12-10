package server

import (
	"encoding/hex"
	"errors"
	"html/template"
	"net/http"
	"time"

	// The `_ "embed"` import adds access to files embedded in the running Go
	// program (smart contracts).
	_ "embed"

	"github.com/NibiruChain/nibiru/v2/bft/libs/rpcmetrics"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm/jsonrpc"

	"github.com/gorilla/mux"
	"github.com/rs/cors"

	gethlog "github.com/ethereum/go-ethereum/log"
	gethrpc "github.com/ethereum/go-ethereum/rpc"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server/types"

	"github.com/NibiruChain/nibiru/v2/app/appconst"
	srvconfig "github.com/NibiruChain/nibiru/v2/app/server/config"
)

//go:embed evm_json_rpc_get.html
var htmlTemplateEvmJsonRpc []byte

func newEVMRPCServer(cfg srvconfig.JSONRPCConfig) *gethrpc.Server {
	responseLimit := cfg.BatchResponseMaxSize
	if responseLimit == 0 {
		responseLimit = srvconfig.DefaultJSONRPCBatchResponseMaxSize
	}

	rpcServer := gethrpc.NewServer()
	rpcServer.SetBatchLimits(cfg.BatchItemLimit(), responseLimit)
	rpcServer.SetHTTPBodyLimit(srvconfig.DefaultJSONRPCHTTPBodyLimit)
	return rpcServer
}

// StartEthereumJSONRPC starts the Ethereum JSON-RPC server and websocket server
// for Nibiru.
func StartEthereumJSONRPC(
	ctx *server.Context,
	clientCtx client.Context,
	tmRPCAddr,
	tmEndpoint string,
	config *srvconfig.Config,
	indexer eth.EVMTxIndexer,
	recorder *rpcmetrics.Recorder,
) (*http.Server, chan struct{}, jsonrpc.WebsocketsServer, error) {
	tmWsClientForRPCApi := ConnectTmWS(tmRPCAddr, tmEndpoint, ctx.Logger)

	// Configure the go-ethereum logger to sync with the ctx.Logger
	gethLogger := gethlog.NewLogger(&LogHandler{
		CmtLogger: ctx.Logger.With("module", "geth"),
	})
	gethlog.SetDefault(gethLogger)

	rpcServer := newEVMRPCServer(config.JSONRPC)

	allowUnprotectedTxs := config.JSONRPC.AllowUnprotectedTxs
	rpcAPIArr := config.JSONRPC.API

	apis := jsonrpc.GetRPCAPIs(ctx, clientCtx, tmWsClientForRPCApi, allowUnprotectedTxs, indexer, rpcAPIArr)

	for _, api := range apis {
		if err := rpcServer.RegisterName(api.Namespace, api.Service); err != nil {
			gethLogger.Error(
				"failed to register service in JSON RPC namespace",
				"namespace", api.Namespace,
				"service", api.Service,
			)
			return nil, nil, nil, err
		}
	}

	observe := recorder.Register("evm_dispatch", rpcServer.RegisteredMethods())
	rpcServer.SetHTTPObserver(func(method string, code int, elapsed time.Duration) {
		observe(method, rpcmetrics.JSONRPCOutcome(code), elapsed)
	})

	// This router for the Ethereum JSON-RPC matches on both the path ("/")
	// and method ("POST", "GET", "PUT") to choose a handler. This allows us
	// to add different behavior based on the type of request to display a
	// webpage if someone visits the RPC URL.
	r := mux.NewRouter()
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		// NGINX's generated request ID is 16 bytes in hex.
		if id := r.Header.Get("X-Request-Id"); len(id) == 32 {
			var decoded [16]byte
			if _, err := hex.Decode(decoded[:], []byte(id)); err == nil {
				ctx.Logger.Debug("EVM JSON-RPC HTTP request", "request_id", id)
			}
		}
		rpcServer.ServeHTTP(w, r)
	}).Methods("POST")
	r.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		startTime := time.Now()
		w.Header().Set("Content-Type", "text/html")
		w.Header().Set("Accept-Ranges", "bytes")
		w.Header().Set("Vary", "User-Agent")
		w.WriteHeader(http.StatusOK)

		tmpl := template.Must(
			template.New("evm_json_rpc_get").
				Parse(string(htmlTemplateEvmJsonRpc)),
		)
		err := tmpl.Execute(w,
			struct {
				Status            string
				NowTime           string
				Web3ClientVersion string
			}{
				Status:            "Active",
				NowTime:           startTime.Format(time.DateTime),
				Web3ClientVersion: appconst.RuntimeVersion(),
			})
		if err != nil {
			http.Error(w, "Internal template error", http.StatusInternalServerError)
		}
	}).Methods("GET")

	handlerWithCors := cors.Default()
	if config.API.EnableUnsafeCORS {
		handlerWithCors = cors.AllowAll()
	}

	httpSrv := &http.Server{
		Addr:              config.JSONRPC.Address,
		Handler:           handlerWithCors.Handler(r),
		ReadHeaderTimeout: config.JSONRPC.HTTPTimeout,
		ReadTimeout:       config.JSONRPC.HTTPTimeout,
		WriteTimeout:      config.JSONRPC.HTTPTimeout,
		IdleTimeout:       config.JSONRPC.HTTPIdleTimeout,
	}
	httpSrvDone := make(chan struct{}, 1)

	ln, err := Listen(httpSrv.Addr, config)
	if err != nil {
		return nil, nil, nil, err
	}

	errCh := make(chan error)
	go func() {
		ctx.Logger.Info("Starting JSON-RPC server", "address", config.JSONRPC.Address)
		if err := httpSrv.Serve(ln); err != nil {
			if errors.Is(err, http.ErrServerClosed) {
				close(httpSrvDone)
				return
			}

			ctx.Logger.Error("failed to start JSON-RPC server", "error", err.Error())
			errCh <- err
		}
	}()

	select {
	case err := <-errCh:
		ctx.Logger.Error("failed to boot JSON-RPC server", "error", err.Error())
		return nil, nil, nil, err
	case <-time.After(types.ServerStartTime): // assume JSON RPC server started successfully
	}

	ctx.Logger.Info("Starting JSON WebSocket server", "address", config.JSONRPC.WsAddress)

	// allocate separate WS connection to Tendermint
	tmWsClientForRPCWs := ConnectTmWS(tmRPCAddr, tmEndpoint, ctx.Logger)
	wsSrv := jsonrpc.NewWebsocketsServer(clientCtx, ctx.Logger, tmWsClientForRPCWs, config, recorder)
	wsSrv.Start()
	return httpSrv, httpSrvDone, wsSrv, nil
}
