package evm_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	codectypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/codec/types"

	"github.com/NibiruChain/nibiru/v2/eth/encoding"
	"github.com/NibiruChain/nibiru/v2/evm"
)

func TestTraceRequestMissingMessage(t *testing.T) {
	txData, err := codectypes.NewAnyWithValue(&evm.LegacyTx{GasLimit: 21_000})
	require.NoError(t, err)
	msg := &evm.MsgEthereumTx{Data: txData}
	empty := &evm.MsgEthereumTx{}
	type msgs = []*evm.MsgEthereumTx

	for _, tc := range []struct {
		name  string
		msg   *evm.MsgEthereumTx
		other msgs
		ok    bool
	}{
		{"complete", msg, msgs{msg}, true},
		{"no message", nil, msgs{msg}, false},
		{"message without a transaction", empty, msgs{msg}, false},
		{"no message in the list", msg, msgs{msg, nil}, false},
		{"list entry without a transaction", msg, msgs{empty}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			registry := encoding.MakeConfig().InterfaceRegistry
			traceTx := &evm.QueryTraceTxRequest{Msg: tc.msg, Predecessors: tc.other}
			traceBlock := &evm.QueryTraceBlockRequest{Txs: append(msgs{tc.msg}, tc.other...)}
			require.NoError(t, traceTx.UnpackInterfaces(registry))
			require.NoError(t, traceBlock.UnpackInterfaces(registry))
			for _, err := range []error{traceTx.Validate(), traceBlock.Validate()} {
				if tc.ok {
					require.NoError(t, err)
				} else {
					require.Equal(t, codes.InvalidArgument, status.Code(err), "%v", err)
				}
			}
		})
	}

	// A request whose encoding leaves the message out.
	cdc := encoding.MakeConfig().Codec
	bz, err := cdc.Marshal(&evm.QueryTraceTxRequest{BlockNumber: 1})
	require.NoError(t, err)
	var decoded evm.QueryTraceTxRequest
	require.NoError(t, cdc.Unmarshal(bz, &decoded))
	require.Equal(t, codes.InvalidArgument, status.Code(decoded.Validate()))

	require.NoError(t, (&evm.QueryTraceBlockRequest{}).Validate(), "a block may have no transactions")
}
