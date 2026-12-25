package simulation

import (
	"math/rand"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types/simulation"
)

// Each operation scheduled by time must run once, in time order, in the first
// block after its time.
func TestTimeOperationQueue(t *testing.T) {
	start := time.Unix(1_000, 0)
	var ran []int
	opAt := func(second int) simulation.FutureOperation {
		return simulation.FutureOperation{
			BlockTime: start.Add(time.Duration(second) * time.Second),
			Op: func(*rand.Rand, *baseapp.BaseApp, sdk.Context, []simulation.Account, string,
			) (simulation.OperationMsg, []simulation.FutureOperation, error) {
				ran = append(ran, second)
				return simulation.NoOpMsg("test", "test", ""), nil, nil
			},
		}
	}

	var queue []simulation.FutureOperation
	queueOperations(NewOperationQueue(), &queue, []simulation.FutureOperation{opAt(3), opAt(1)})
	queueOperations(NewOperationQueue(), &queue, []simulation.FutureOperation{opAt(2)})

	runBlockAt := func(second int) []int {
		ran = nil
		numRan, _ := runQueuedTimeOperations(&queue, 1, start.Add(time.Duration(second)*time.Second),
			t, nil, nil, sdk.Context{}, nil, NewLogWriter(false), func(_, _, _ string) {}, false, "")
		require.Len(t, ran, numRan)
		return ran
	}
	require.Empty(t, runBlockAt(1))
	require.Equal(t, []int{1, 2}, runBlockAt(3))
	require.Equal(t, []int{3}, runBlockAt(4))
	require.Empty(t, runBlockAt(5))
}
