package jsonrpc_test

import (
	"context"
	"errors"
	"math/big"
	"testing"

	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	cmtbytes "github.com/NibiruChain/nibiru/v2/bft/libs/bytes"
	cmtlog "github.com/NibiruChain/nibiru/v2/bft/libs/log"
	cmtrpcclient "github.com/NibiruChain/nibiru/v2/bft/rpc/client"
	tmrpctypes "github.com/NibiruChain/nibiru/v2/bft/rpc/core/types"
	"github.com/NibiruChain/nibiru/v2/bft/state"
	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/jsonrpc"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
)

// traceBlockClient serves one fixed block and records the trace request that the
// backend sends to the EVM module.
type traceBlockClient struct {
	cmtrpcclient.Client
	block      *tmrpctypes.ResultBlock
	results    *tmrpctypes.ResultBlockResults
	resultsErr error
	traceBlock evm.QueryTraceBlockRequest
	traceTx    evm.QueryTraceTxRequest
}

func (c *traceBlockClient) Block(context.Context, *int64) (*tmrpctypes.ResultBlock, error) {
	return c.block, nil
}

func (c *traceBlockClient) BlockResults(context.Context, *int64) (*tmrpctypes.ResultBlockResults, error) {
	return c.results, c.resultsErr
}

func (c *traceBlockClient) ConsensusParams(context.Context, *int64) (*tmrpctypes.ResultConsensusParams, error) {
	return &tmrpctypes.ResultConsensusParams{ConsensusParams: *cmttypes.DefaultConsensusParams()}, nil
}

func (c *traceBlockClient) ABCIQueryWithOptions(
	_ context.Context, path string, data cmtbytes.HexBytes, _ cmtrpcclient.ABCIQueryOptions,
) (*tmrpctypes.ResultABCIQuery, error) {
	var value []byte
	var err error
	switch path {
	case "/eth.evm.v1.Query/TraceBlock":
		if err = c.traceBlock.Unmarshal(data); err == nil {
			value, err = (&evm.QueryTraceBlockResponse{Data: []byte("[]")}).Marshal()
		}
	case "/eth.evm.v1.Query/TraceTx":
		if err = c.traceTx.Unmarshal(data); err == nil {
			value, err = (&evm.QueryTraceTxResponse{Data: []byte("{}")}).Marshal()
		}
	default:
		err = errors.New("unexpected query " + path)
	}
	if err != nil {
		return nil, err
	}
	return &tmrpctypes.ResultABCIQuery{Response: abci.ResponseQuery{Value: value, Height: 1}}, nil
}

type traceIndexer struct {
	eth.EVMTxIndexer
	result eth.TxResult
}

func (i traceIndexer) GetByTxHash(gethcommon.Hash) (*eth.TxResult, error) { return &i.result, nil }

// A trace runs the Ethereum transactions of the block's own list. It leaves out a
// transaction that failed before execution, because it changed no EVM state.
func TestTraceSkipsTransactionsThatDidNotRun(t *testing.T) {
	enc := app.MakeEncodingConfig()
	sender := evmtest.NewEthPrivAcc()
	to := gethcommon.HexToAddress("0x1234")
	chainID := big.NewInt(appconst.ETH_CHAIN_ID_DEFAULT)
	signer := gethcore.LatestSignerForChainID(chainID)
	var txs cmttypes.Txs
	var hashes []string
	for nonce := range uint64(3) {
		msg := evm.NewTx(&evm.EvmTxArgs{
			ChainID: chainID, Nonce: nonce,
			GasLimit: 21_000, GasPrice: evm.BASE_FEE_WEI, Amount: big.NewInt(1), To: &to,
		})
		msg.From = sender.EthAddr.Hex()
		require.NoError(t, msg.Sign(signer, sender.KeyringSigner))
		tx, err := msg.BuildTx(enc.TxConfig.NewTxBuilder(), appconst.DENOM_UNIBI)
		require.NoError(t, err)
		bz, err := enc.TxConfig.TxEncoder()(tx)
		require.NoError(t, err)
		txs, hashes = append(txs, bz), append(hashes, msg.AsTransaction().Hash().Hex())
	}

	const height = 10
	fixed := &traceBlockClient{
		block: &tmrpctypes.ResultBlock{Block: &cmttypes.Block{
			Header: cmttypes.Header{Height: height}, Data: cmttypes.Data{Txs: txs},
		}},
		results: &tmrpctypes.ResultBlockResults{Height: height, TxsResults: []*abci.ExecTxResult{
			{}, {Code: 5, Log: "insufficient funds"}, {},
		}},
	}
	ctx := client.Context{}.WithChainID("nibiru-localnet-0").WithClient(fixed).
		WithTxConfig(enc.TxConfig).WithInterfaceRegistry(enc.InterfaceRegistry).WithCodec(enc.Codec)
	backend := jsonrpc.NewBackend(server.NewDefaultContext(), cmtlog.NewNopLogger(), ctx, false,
		traceIndexer{result: eth.TxResult{Height: height, TxIndex: 2, EthTxIndex: 1}})
	hashesOf := func(msgs []*evm.MsgEthereumTx) (out []string) {
		for _, msg := range msgs {
			out = append(out, msg.Hash)
		}
		return out
	}

	_, err := backend.TraceBlock(rpc.BlockNumber(height), nil, fixed.block)
	require.NoError(t, err)
	require.Equal(t, []string{hashes[0], hashes[2]}, hashesOf(fixed.traceBlock.Txs))

	_, err = backend.TraceTransaction(gethcommon.HexToHash(hashes[2]), nil)
	require.NoError(t, err)
	require.Equal(t, hashes[2], fixed.traceTx.Msg.Hash)
	require.Equal(t, []string{hashes[0]}, hashesOf(fixed.traceTx.Predecessors))

	// A node with "discard_abci_responses" has no block results. It says so.
	fixed.resultsErr = state.ErrFinalizeBlockResponsesNotPersisted
	_, err = backend.TraceBlock(rpc.BlockNumber(height), nil, fixed.block)
	require.ErrorIs(t, err, state.ErrFinalizeBlockResponsesNotPersisted)
	_, err = backend.TraceTransaction(gethcommon.HexToHash(hashes[2]), nil)
	require.ErrorIs(t, err, state.ErrFinalizeBlockResponsesNotPersisted)
}
