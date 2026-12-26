package app_test

import (
	"bytes"
	"testing"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

// A node with a memory cache size below the minimum starts and says so.
func TestLowWasmMemoryCacheSizeIsIgnored(t *testing.T) {
	for size, warned := range map[int]bool{0: false, 20: true, 100: false} {
		var out bytes.Buffer
		app.NewNibiruApp(log.NewTMLogger(&out), tmdb.NewMemDB(), nil, true, sims.AppOptionsMap{
			flags.FlagHome:           t.TempDir(),
			"wasm.memory_cache_size": size,
		})
		require.Equal(t, warned, bytes.Contains(out.Bytes(), []byte("wasm.memory_cache_size is below the minimum")), "size %d: %s", size, out.String())
	}
}
