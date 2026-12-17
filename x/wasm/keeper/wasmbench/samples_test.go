//go:build wasmbench

package wasmbench

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestWriteProvisionalRecord(t *testing.T) {
	var output bytes.Buffer
	require.NoError(t, WriteRecord(&output, Record{Provisional: true}, []float64{1}))
	var decoded map[string]any
	require.NoError(t, json.Unmarshal(output.Bytes(), &decoded))
	require.Equal(t, true, decoded["provisional"])
}
