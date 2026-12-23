package jsonrpc

import (
	"encoding/json"
	"math/big"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"
)

func TestFilterCriteriaUnmarshalJSON(t *testing.T) {
	addr := "0x00000000000000000000000000000000000000aa"
	topic := "0x00000000000000000000000000000000000000000000000000000000000000bb"

	var fc FilterCriteria
	require.NoError(t, json.Unmarshal([]byte(`{
		"fromBlock": "0x1", "toBlock": "latest",
		"address": "`+addr+`",
		"topics": [null, "`+topic+`", ["`+topic+`", null]]
	}`), &fc))
	require.Equal(t, big.NewInt(1), fc.FromBlock)
	require.Equal(t, big.NewInt(-2), fc.ToBlock) // rpc.LatestBlockNumber
	require.Equal(t, []common.Address{common.HexToAddress(addr)}, fc.Addresses)
	require.Equal(t, [][]common.Hash{nil, {common.HexToHash(topic)}, nil}, fc.Topics)

	fc = FilterCriteria{}
	require.NoError(t, json.Unmarshal([]byte(`{"address": ["`+addr+`"]}`), &fc))
	require.Len(t, fc.Addresses, 1)

	for _, tc := range []struct{ body, err string }{
		{`{"blockHash": "` + topic + `", "fromBlock": "0x1"}`, "cannot specify both"},
		{`{"address": 7}`, "invalid addresses"},
		{`{"address": ["0x01"]}`, "invalid address at index 0"},
		{`{"topics": [null, null, null, null, null]}`, "exceed max topics"},
		{`{"topics": [7]}`, "invalid topic"},
	} {
		err := json.Unmarshal([]byte(tc.body), &FilterCriteria{})
		require.ErrorContains(t, err, tc.err, tc.body)
	}
}
