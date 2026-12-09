package eventattrs

import (
	"testing"

	"github.com/stretchr/testify/require"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
)

func TestOrderedTake(t *testing.T) {
	var attrs Ordered
	attrs.Set(abci.EventAttribute{Key: "z", Value: "first"})
	attrs.Set(abci.EventAttribute{Key: "a", Value: "middle"})
	attrs.Set(abci.EventAttribute{Key: "z", Value: "last", Index: true})
	result := attrs.Take()
	require.Empty(t, attrs.Take())
	attrs.Set(abci.EventAttribute{Key: "z", Value: "next event"})
	require.Equal(t, []abci.EventAttribute{
		{Key: "z", Value: "last", Index: true},
		{Key: "a", Value: "middle"},
	}, result)
}
