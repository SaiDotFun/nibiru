//go:build wasmbench

package keeper_test

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"testing"

	tmdb "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const (
	sweepPebble = "pebble"
	sweepMemory = "memory"
)

type saiSweepSample struct {
	chain   *app.NibiruApp
	fixture saiSweepFixture
	flush   func()
	close   func()
}

func newSaiSweepSample(t *testing.T, artifacts map[string]sweepArtifact, workload saiSweepWorkload, store string) saiSweepSample {
	t.Helper()
	var db tmdb.DB
	switch store {
	case sweepPebble:
		var err error
		db, err = tmdb.NewDB("sweep", tmdb.PebbleDBBackend, t.TempDir())
		require.NoError(t, err, "build with -tags wasmbench,pebbledb to register the Pebble backend")
	case sweepMemory:
		db = tmdb.NewMemDB()
	default:
		t.Fatalf("unknown sweep store %q", store)
	}

	// Each sample starts with fresh app state. Release the shared IBC and
	// contract VM along with the DB after collecting the result.
	var chain *app.NibiruApp
	var engine wasmtypes.WasmEngine
	func() {
		previous := app.WasmEngineDecorator
		defer func() { app.WasmEngineDecorator = previous }()
		app.WasmEngineDecorator = func(vm wasmtypes.WasmEngine) wasmtypes.WasmEngine {
			engine = vm
			if previous != nil {
				return previous(vm)
			}
			return vm
		}
		chain, _ = testapp.NewNibiruTestAppWithDB(db, app.GenesisState{})
	}()
	closed := false
	closeSample := func() {
		if !closed {
			closed = true
			engine.Cleanup()
			require.NoError(t, db.Close())
		}
	}
	t.Cleanup(closeSample)
	sample := saiSweepSample{chain: chain, close: closeSample}

	fixture := setupSaiSweep(t, chain, testapp.NewContext(chain), artifacts, workload)
	header := fixture.ctx.BlockHeader()
	begin := sdk.RequestBeginBlock{Header: header}
	if store == sweepPebble {
		// The fixture advances synthetic blocks without committing them. Start
		// the store at the height immediately before the measured EndBlock.
		require.NoError(t, chain.CommitMultiStore().SetInitialVersion(header.Height-1))
		chain.Commit()
		require.Equal(t, header.Height-1, chain.LastBlockHeight())
		chain.BeginBlock(begin)
		// BeginBlock already branches the committed multistore for delivery.
		fixture.ctx = chain.NewContext(false, header)
	} else {
		// The old replay branches the uncommitted setup cache.
		fixture.ctx, sample.flush = fixture.ctx.CacheContext()
		chain.BeginBlocker(fixture.ctx, begin)
	}
	sample.fixture = fixture

	return sample
}

type saiSweepHashes struct {
	Events, Perp, Vault, Trader [32]byte
}

func hashSaiSweep(t *testing.T, sample saiSweepSample, events any) saiSweepHashes {
	t.Helper()
	hash := func(value any) [32]byte {
		encoded, err := json.Marshal(value)
		require.NoError(t, err)
		return sha256.Sum256(encoded)
	}
	chain, fixture := sample.chain, sample.fixture
	hashContract := func(contract sdk.AccAddress) [32]byte {
		var records [][2]string
		chain.WasmKeeper.IterateContractState(fixture.ctx, contract, func(key, value []byte) bool {
			records = append(records, [2]string{fmt.Sprintf("%x", key), fmt.Sprintf("%x", value)})
			return false
		})
		return hash(records)
	}
	return saiSweepHashes{
		Events: hash(events),
		Perp:   hashContract(fixture.perp),
		Vault:  hashContract(fixture.vault),
		Trader: hash(chain.BankKeeper.GetAllBalances(fixture.ctx, fixture.trader).String()),
	}
}
