package app

import (
	"context"
	"path/filepath"
	"time"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const wasmWarmupBudget = 5 * time.Minute

func wasmDataDir(home string) string {
	return filepath.Join(home, "data", "wasm")
}

// WarmWasmCache fills the local compiled-module cache from committed code
// metadata. It runs before the node starts serving ABCI.
func (app *NibiruApp) WarmWasmCache(ctx context.Context, home string) error {
	if app.LastBlockHeight() == 0 || ctx.Err() != nil {
		return ctx.Err()
	}

	// Share the disk cache with the application. Use a separate VM so temporary
	// pins cannot affect either contract or IBC client pins in the live VM.
	vm, err := wasmvm.NewVM(wasmDataDir(home), "", wasmVmContractMemoryLimit, false, 0)
	if err != nil {
		return err
	}
	defer vm.Cleanup()

	sdkCtx := app.NewUncachedContext(true, cmtproto.Header{Height: app.LastBlockHeight()})
	logger := app.WasmKeeper.Logger(sdkCtx)
	logger.Info("warming Wasm module cache", "budget", wasmWarmupBudget)

	budget, cancel := context.WithTimeout(ctx, wasmWarmupBudget)
	defer cancel()
	seen := make(map[string]struct{})
	var failed int
	app.WasmKeeper.IterateCodeInfos(sdkCtx, func(id uint64, info wasmtypes.CodeInfo) bool {
		if budget.Err() != nil {
			return true
		}
		key := string(info.CodeHash)
		if _, found := seen[key]; found {
			return false
		}
		seen[key] = struct{}{}
		// Pin recompiles only on a disk miss. Release each module before
		// moving on to keep warmup memory independent of the number of codes.
		if err := vm.Pin(info.CodeHash); err != nil {
			failed++
			logger.Error("could not warm Wasm module", "code_id", id, "error", err)
		} else if err := vm.Unpin(info.CodeHash); err != nil {
			failed++
			logger.Error("could not release temporary Wasm pin", "code_id", id, "error", err)
			return true
		}
		if len(seen)%20 == 0 {
			logger.Info("Wasm module cache warmup progress", "checked", len(seen), "failed", failed)
		}
		return false
	})
	if err := ctx.Err(); err != nil {
		return err
	}
	if budget.Err() != nil {
		logger.Info("Wasm module cache warmup reached its time budget", "checked", len(seen), "failed", failed)
		return nil
	}
	logger.Info("Wasm module cache warmup finished", "checked", len(seen), "failed", failed)
	return nil
}
