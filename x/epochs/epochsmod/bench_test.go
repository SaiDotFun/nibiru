package epochsmod_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/epochs/epochsmod"
)

// BenchmarkBeginBlock compares the native loop, a contract call every block,
// and the raw deadline read that calls the contract only when due. Rollover
// is the daily boundary with the x-mint callback. gas/op adds the block
// meter and the epochs contract call; the mint callback meters its own gas
// in every mode, so it is left out.
func BenchmarkBeginBlock(b *testing.B) {
	blocks := map[string]time.Time{
		"ordinary": boundary.Add(-time.Second),
		"rollover": boundary,
	}
	for _, mode := range []string{"native", "every_block", "deadline"} {
		chain, base := newEpochsChain(b, mode != "native")
		k := *chain.EpochsKeeper
		addr, _ := k.ContractAddr(base)
		require.Equal(b, mode != "native", addr != nil)
		if addr != nil {
			// The first block after activation writes the deadline key.
			_, err := k.RunContractEpochs(base, addr)
			require.NoError(b, err)
			require.False(b, k.ContractDue(base, addr))
		}
		for _, block := range []string{"ordinary", "rollover"} {
			b.Run(mode+"/"+block, func(b *testing.B) {
				var gas uint64
				for i := 0; i < b.N; i++ {
					// Each block starts from the same state.
					ctx, _ := base.WithBlockTime(blocks[block]).WithBlockHeight(78).
						WithGasMeter(sdk.NewInfiniteGasMeter()).CacheContext()
					switch mode {
					case "every_block":
						used, err := k.RunContractEpochs(ctx, addr)
						require.NoError(b, err)
						gas += used
					case "deadline":
						// BeginBlocker's contract branch, keeping the call's gas.
						addr, _ := k.ContractAddr(ctx)
						if k.ContractDue(ctx, addr) {
							used, err := k.RunContractEpochs(ctx, addr)
							require.NoError(b, err)
							gas += used
						}
					default:
						epochsmod.BeginBlocker(ctx, k)
					}
					gas += ctx.GasMeter().GasConsumed()
				}
				b.ReportMetric(float64(gas)/float64(b.N), "gas/op")
			})
		}
	}
}
