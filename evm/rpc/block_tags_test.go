package rpc

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// Every block tag means the same block in both parameter types.
func TestBlockTagsAgree(t *testing.T) {
	for _, tag := range []string{
		BlockParamEarliest, BlockParamLatest, BlockParamFinalized, BlockParamSafe, BlockParamPending,
	} {
		data, err := json.Marshal(tag)
		require.NoError(t, err)
		var number BlockNumber
		require.NoError(t, json.Unmarshal(data, &number), tag)
		var numberOrHash BlockNumberOrHash
		require.NoError(t, json.Unmarshal(data, &numberOrHash), tag)
		require.Equal(t, number, *numberOrHash.BlockNumber, tag)
	}
}
