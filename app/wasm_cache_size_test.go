package app_test

import (
	"bytes"
	"testing"
	"time"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/appconst"
	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/eth"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// A node with a memory cache size below the minimum starts, says so, and
// repeats it at block 5,000. The blocks go through the ABCI server, as in a node.
func TestLowWasmMemoryCacheSizeIsIgnored(t *testing.T) {
	chainID := eth.EIP155ChainID_Testnet
	genesis := genesisWithAccount(t, sdk.AccAddress("operator____________"), sdk.NewInt64Coin(appconst.DENOM_UNIBI, 1_000_000))
	for size, warned := range map[int]int{0: 0, 20: 1, 100: 0} {
		var out bytes.Buffer
		warnings := func() int {
			defer out.Reset()
			return bytes.Count(out.Bytes(), []byte("wasm.memory_cache_size is below the minimum"))
		}
		node := app.NewNibiruApp(log.NewTMLogger(&out), tmdb.NewMemDB(), nil, true, sims.AppOptionsMap{
			flags.FlagHome:           t.TempDir(),
			"wasm.memory_cache_size": size,
		}, baseapp.SetChainID(chainID)).ABCIServer()
		require.Equal(t, warned, warnings(), "size %d at startup", size)

		now := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
		_, err := node.InitChain(t.Context(), &abci.RequestInitChain{
			Time: now, ChainId: chainID, InitialHeight: 4999,
			ConsensusParams: sims.DefaultConsensusParams, AppStateBytes: genesis,
		})
		require.NoError(t, err)
		for height := int64(4999); height <= 5001; height++ {
			now = now.Add(time.Second)
			_, err := node.FinalizeBlock(t.Context(), &abci.RequestFinalizeBlock{Height: height, Time: now})
			require.NoError(t, err)
			_, err = node.Commit(t.Context(), &abci.RequestCommit{})
			require.NoError(t, err)
			want := 0
			if height == 5000 {
				want = warned
			}
			require.Equal(t, want, warnings(), "size %d at height %d", size, height)
		}
	}
}
