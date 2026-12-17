package app

import (
	"context"
	"encoding/hex"
	"os"
	"path/filepath"
	"time"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	ibcwasmtypes "github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/types"
	"github.com/NibiruChain/nibiru/v2/lib/wasmvm"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

const wasmWarmupBudget = 5 * time.Minute

func wasmDataDir(home string) string {
	return filepath.Join(home, "data", "wasm")
}

// WarmWasmCache runs before ABCI starts. The worker owns its VM and may
// finish an in-flight native call after the deadline without locking the live VM.
func (app *NibiruApp) WarmWasmCache(ctx context.Context, home string) error {
	height := app.LastBlockHeight()
	if height == 0 || ctx.Err() != nil {
		return ctx.Err()
	}
	budget, cancel := context.WithTimeout(ctx, wasmWarmupBudget)
	defer cancel()

	logger := app.Logger()
	logger.Info("warming Wasm module cache", "budget", wasmWarmupBudget)
	prepared, err := waitForWasmWarmup(budget, func(publishPins func(*wasmvm.VM) bool) error {
		return app.prepareWasmCache(budget, wasmDataDir(home), height, publishPins)
	})
	if prepared != nil {
		// Both keepers hold this VM pointer. Replace its cache before either
		// keeper can serve requests, then release the old cache off the startup path.
		previous := *app.wasmVM
		*app.wasmVM = *prepared
		go previous.Cleanup()
	}
	if err != nil && ctx.Err() == nil {
		logger.Info("Wasm module cache warmup ended early", "error", err)
	}
	return ctx.Err()
}

// The unbuffered handoff transfers ownership only while startup is waiting.
func waitForWasmWarmup(ctx context.Context, work func(publishPins func(*wasmvm.VM) bool) error) (*wasmvm.VM, error) {
	pins := make(chan *wasmvm.VM)
	done := make(chan error, 1)
	go func() {
		done <- work(func(vm *wasmvm.VM) bool {
			select {
			case pins <- vm:
				return true
			case <-ctx.Done():
				return false
			}
		})
	}()
	var prepared *wasmvm.VM
	for {
		select {
		case prepared = <-pins:
		case err := <-done:
			return prepared, err
		case <-ctx.Done():
			return prepared, ctx.Err()
		}
	}
}

func (app *NibiruApp) prepareWasmCache(ctx context.Context, dataDir string, height int64, publishPins func(*wasmvm.VM) bool) error {
	state, err := app.CommitMultiStore().CacheMultiStoreWithVersion(height)
	if err != nil {
		return err
	}
	sdkCtx := sdk.NewContext(state, cmtproto.Header{Height: height}, true, app.Logger())
	logger := app.WasmKeeper.Logger(sdkCtx)
	pinned, err := ibcwasmtypes.GetAllChecksums(sdkCtx, app.appCodec)
	if err != nil {
		logger.Error("could not read pinned IBC Wasm codes", "error", err)
	}
	// Prioritize the contracts whose committed state supplies startup metadata,
	// even when their code isn't marked as pinned on-chain.
	startupIDs := make(map[uint64]struct{}, 2)
	for _, contractAddr := range []func(sdk.Context) (sdk.AccAddress, bool){app.UpgradeKeeper.ContractAddr, app.ConsensusKeeper.ContractAddr} {
		if addr, found := contractAddr(sdkCtx); found {
			if info := app.WasmKeeper.GetContractInfo(sdkCtx, addr); info != nil {
				startupIDs[info.CodeID] = struct{}{}
			}
		}
	}
	var codes, startupCodes []wasmvm.Checksum
	app.WasmKeeper.IterateCodeInfos(sdkCtx, func(id uint64, info wasmtypes.CodeInfo) bool {
		if ctx.Err() != nil {
			return true
		}
		if app.WasmKeeper.IsPinnedCode(sdkCtx, id) {
			pinned = append(pinned, info.CodeHash)
		} else {
			codes = append(codes, info.CodeHash)
		}
		if _, startup := startupIDs[id]; startup {
			startupCodes = append(startupCodes, info.CodeHash)
		}
		return false
	})
	if err := ctx.Err(); err != nil {
		return err
	}

	vm, err := app.newWasmVM(dataDir)
	if err != nil {
		return err
	}
	keep := false
	defer func() {
		if !keep {
			vm.Cleanup()
		}
	}()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Keep a separate reader for cache work after the pinned VM is published.
	reader, err := wasmvm.NewVM(dataDir, "", wasmVmContractMemoryLimit, false, 0)
	if err != nil {
		return err
	}
	defer reader.Cleanup()
	compiler, err := reader.NewModuleCache(ctx)
	if err != nil {
		return err
	}
	defer compiler.Close()

	seen := make(map[string]struct{})
	var failed int
	visit := func(vm *wasmvm.VM, checksums []wasmvm.Checksum, pin bool) {
		for _, checksum := range checksums {
			if ctx.Err() != nil {
				return
			}
			key := string(checksum)
			if _, found := seen[key]; found {
				continue
			}
			seen[key] = struct{}{}
			fill := func() error {
				return compiler.Compile(ctx, checksum)
			}
			if err := warmWasmArtifact(ctx, vm, checksum, compiler.Path(checksum), pin, fill); err != nil {
				failed++
				logger.Error("could not warm Wasm module", "checksum", hex.EncodeToString(checksum), "pin", pin, "error", err)
			}
			if len(seen)%20 == 0 {
				logger.Info("Wasm module cache warmup progress", "checked", len(seen), "failed", failed)
			}
		}
	}
	visit(vm, startupCodes, true)
	pinSet := make(map[string]struct{}, len(pinned))
	for _, checksum := range pinned {
		pinSet[string(checksum)] = struct{}{}
	}
	for _, checksum := range startupCodes {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if _, keep := pinSet[string(checksum)]; !keep {
			if err := vm.Unpin(checksum); err != nil {
				logger.Error("could not release temporary startup Wasm pin", "checksum", hex.EncodeToString(checksum), "error", err)
			}
		}
	}
	visit(vm, pinned, true)
	if err := ctx.Err(); err != nil {
		return err
	}
	if !publishPins(vm) {
		return ctx.Err()
	}
	keep = true
	if err := ctx.Err(); err != nil {
		return err
	}
	visit(reader, codes, false)
	logger.Info("Wasm module cache warmup finished", "checked", len(seen), "failed", failed)
	return ctx.Err()
}

func warmWasmArtifact(ctx context.Context, vm *wasmvm.VM, checksum wasmvm.Checksum, path string, pin bool, fill func() error) error {
	if _, err := os.Stat(path); os.IsNotExist(err) {
		if err := fill(); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	if !pin {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := vm.Pin(checksum); err != nil {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := fill(); err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		return vm.Pin(checksum)
	}
	return nil
}
