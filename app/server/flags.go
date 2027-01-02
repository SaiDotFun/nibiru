package server

// Tendermint/cosmos-sdk full-node start flags
const (
	WithTendermint = "with-tendermint"
	Address        = "address"
	Transport      = "transport"
	TraceStore     = "trace-store"
	CPUProfile     = "cpu-profile"
	// The type of database for application and snapshots databases
	AppDBBackend = "app-db-backend"
)

// GRPC-related flags.
const (
	GRPCOnly       = "grpc-only"
	GRPCEnable     = "grpc.enable"
	GRPCAddress    = "grpc.address"
	GRPCWebEnable  = "grpc-web.enable"
	GRPCWebAddress = "grpc-web.address"
)

// Cosmos API flags
const (
	RPCEnable         = "api.enable"
	EnabledUnsafeCors = "api.enabled-unsafe-cors"
)

// JSON-RPC flags
const (
	JSONRPCEnable               = "json-rpc.enable"
	JSONRPCAPI                  = "json-rpc.api"
	JSONRPCAddress              = "json-rpc.address"
	JSONWsAddress               = "json-rpc.ws-address"
	JSONRPCGasCap               = "json-rpc.gas-cap"
	JSONRPCEVMTimeout           = "json-rpc.evm-timeout"
	JSONRPCEthCallMaxConcurrent = "json-rpc.eth-call-max-concurrent"
	JSONRPCTxFeeCap             = "json-rpc.txfee-cap"
	JSONRPCFilterCap            = "json-rpc.filter-cap"
	JSONRPCLogsCap              = "json-rpc.logs-cap"
	JSONRPCBlockRangeCap        = "json-rpc.block-range-cap"
	JSONRPCHTTPTimeout          = "json-rpc.http-timeout"
	JSONRPCHTTPIdleTimeout      = "json-rpc.http-idle-timeout"
	JSONRPCAllowUnprotectedTxs  = "json-rpc.allow-unprotected-txs"
	JSONRPCMaxOpenConnections   = "json-rpc.max-open-connections"
	JSONRPCEnableIndexer        = "json-rpc.enable-indexer"
	JSONRPCEnableMetrics        = "metrics"
)

// EVM flags
const (
	EVMTracer         = "evm.tracer"
	EVMMaxTxGasWanted = "evm.max-tx-gas-wanted"
)

// TLS flags
const (
	TLSCertPath = "tls.certificate-path"
	TLSKeyPath  = "tls.key-path"
)
