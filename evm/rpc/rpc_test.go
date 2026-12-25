// Copyright (c) 2023-2024 Nibi, Inc.
package rpc_test

import (
	"math/big"
	"testing"

	sdkmath "cosmossdk.io/math"
	gethcommon "github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/ethclient"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/stretchr/testify/require"
	"github.com/stretchr/testify/suite"

	cmttypes "github.com/NibiruChain/nibiru/v2/bft/types"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
	"github.com/NibiruChain/nibiru/v2/evm/rpc"
)

type SuiteRPC struct {
	suite.Suite
}

func TestSuiteRPC(t *testing.T) {
	suite.Run(t, new(SuiteRPC))
}

func (s *SuiteRPC) TestRawTxToEthTx() {
	type TestCase struct {
		tx        cmttypes.Tx
		clientCtx client.Context
		wantErr   string
	}
	type TestCaseSetupFn = func() TestCase

	for _, tcSetup := range []TestCaseSetupFn{
		func() TestCase {
			_, _, clientCtx := evmtest.NewEthTxMsgAsCmt(s.T())
			txBz := []byte("tx")
			return TestCase{
				tx:        txBz,      // invalid bytes
				clientCtx: clientCtx, // valid clientCtx
				wantErr:   "failed to unmarshal JSON",
			}
		},
		func() TestCase {
			txBz, _, clientCtx := evmtest.NewEthTxMsgAsCmt(s.T())
			return TestCase{
				tx:        txBz,      // valid bytes
				clientCtx: clientCtx, // valid clientCtx
				wantErr:   "",        // happy
			}
		},
	} {
		tc := tcSetup()
		ethTxs, err := rpc.RawTxToEthTx(tc.clientCtx, tc.tx)
		if tc.wantErr != "" {
			s.Require().ErrorContains(err, tc.wantErr, "ethTxs: %s", ethTxs)
			continue
		}
		s.Require().NoError(err, "ethTxs: %s", ethTxs)
	}
}

func (s *SuiteRPC) TestEthHeaderFromTendermint() {
	for _, block := range []*cmttypes.Block{
		// Some happy path test cases for good measure
		cmttypes.MakeBlock(1, []cmttypes.Tx{}, nil, nil),
		cmttypes.MakeBlock(420, []cmttypes.Tx{}, nil, nil),
	} {
		ethHeader := rpc.EthHeaderFromTendermint(
			block.Header, gethcore.Bloom{}, sdkmath.NewInt(1).BigInt())
		s.NotNil(ethHeader)
		s.Equal(block.Height, ethHeader.Number.Int64())
		s.Equal(gethcore.EmptyRootHash, ethHeader.TxHash)
		formatted := rpc.FormatBlock(block.Header, 0, 0, nil, nil, gethcore.Bloom{}, gethcommon.Address{}, nil)
		s.Equal(ethHeader.TxHash, formatted["transactionsRoot"])
	}

	block := cmttypes.MakeBlock(1, []cmttypes.Tx{[]byte("tx")}, nil, nil)
	ethHeader := rpc.EthHeaderFromTendermint(block.Header, gethcore.Bloom{}, sdkmath.NewInt(1).BigInt())
	s.Equal([]byte(block.DataHash), ethHeader.TxHash.Bytes())
}

type blockResponse map[string]any

func (b blockResponse) GetBlockByNumber(string, bool) map[string]any        { return b }
func (b blockResponse) GetBlockByHash(gethcommon.Hash, bool) map[string]any { return b }

func TestBlockWithoutEthereumTransactions(t *testing.T) {
	// A nonempty BFT block can have no transactions visible to ethclient.
	block := cmttypes.MakeBlock(1, []cmttypes.Tx{[]byte("tx")}, nil, nil)
	block.Header.AppHash = make([]byte, 32)
	block.Header.ValidatorsHash = make([]byte, 32)
	body := rpc.FormatBlock(block.Header, 0, 1, big.NewInt(0), []any{}, gethcore.Bloom{}, gethcommon.Address{}, nil)

	server := gethrpc.NewServer()
	defer server.Stop()
	require.NoError(t, server.RegisterName("eth", blockResponse(body)))
	client := ethclient.NewClient(gethrpc.DialInProc(server))
	defer client.Close()

	byNumber, err := client.BlockByNumber(t.Context(), big.NewInt(block.Height))
	require.NoError(t, err)
	byHash, err := client.BlockByHash(t.Context(), gethcommon.BytesToHash(block.Header.Hash()))
	require.NoError(t, err)
	require.Equal(t, gethcore.EmptyTxsHash, byNumber.TxHash())
	require.Equal(t, gethcore.EmptyTxsHash, byHash.TxHash())
}
