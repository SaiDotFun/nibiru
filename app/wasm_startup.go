package app

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io/fs"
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
	var codes []wasmvm.Checksum
	app.WasmKeeper.IterateCodeInfos(sdkCtx, func(id uint64, info wasmtypes.CodeInfo) bool {
		if ctx.Err() != nil {
			return true
		}
		if app.WasmKeeper.IsPinnedCode(sdkCtx, id) {
			pinned = append(pinned, info.CodeHash)
		} else {
			codes = append(codes, info.CodeHash)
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

	// Compile in a sibling directory on the same filesystem. Even older FFI
	// libraries can then publish complete artifacts with an atomic rename.
	tmp, err := os.MkdirTemp(dataDir, ".warmup-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	compiler, err := wasmvm.NewVM(tmp, "", wasmVmContractMemoryLimit, false, 0)
	if err != nil {
		return err
	}
	defer compiler.Cleanup()
	if err := ctx.Err(); err != nil {
		return err
	}
	cacheDir, err := discoverWasmCacheDir(compiler, tmp)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Join(dataDir, cacheDir), 0o755); err != nil {
		return err
	}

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
			name := hex.EncodeToString(checksum) + ".module"
			path := filepath.Join(dataDir, cacheDir, name)
			fill := func() error {
				return compileWasmArtifact(ctx, vm, compiler, checksum, filepath.Join(tmp, cacheDir, name), path)
			}
			if err := warmWasmArtifact(ctx, vm, checksum, path, pin, fill); err != nil {
				failed++
				logger.Error("could not warm Wasm module", "checksum", hex.EncodeToString(checksum), "pin", pin, "error", err)
			}
			if len(seen)%20 == 0 {
				logger.Info("Wasm module cache warmup progress", "checked", len(seen), "failed", failed)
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
	if len(codes) != 0 {
		// The pinned VM now belongs to startup and may become live at any
		// point. Use a different handle for potentially blocking cache reads.
		reader, err := wasmvm.NewVM(dataDir, "", wasmVmContractMemoryLimit, false, 0)
		if err != nil {
			return err
		}
		defer reader.Cleanup()
		visit(reader, codes, false)
	}
	logger.Info("Wasm module cache warmup finished", "checked", len(seen), "failed", failed)
	return ctx.Err()
}

// An empty module in the private directory reveals the linked VM's compiler
// and target cache path without duplicating its versioning and hashing in Go.
func discoverWasmCacheDir(compiler *wasmvm.VM, tmp string) (string, error) {
	checksum, err := compiler.StoreCodeUnchecked([]byte("\x00asm\x01\x00\x00\x00"))
	if err != nil {
		return "", err
	}
	name := hex.EncodeToString(checksum) + ".module"
	var dir string
	err = filepath.WalkDir(filepath.Join(tmp, "cache", "modules"), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !entry.IsDir() && entry.Name() == name {
			dir = filepath.Dir(path)
			return fs.SkipAll
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	if dir == "" {
		return "", fmt.Errorf("could not find the Wasm compiler's cache directory")
	}
	if err := compiler.RemoveCode(checksum); err != nil {
		return "", err
	}
	return filepath.Rel(tmp, dir)
}

func compileWasmArtifact(ctx context.Context, vm, compiler *wasmvm.VM, checksum wasmvm.Checksum, staged, destination string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	wasm, err := vm.GetCode(checksum)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stored, err := compiler.StoreCodeUnchecked(wasm)
	if err != nil {
		return err
	}
	defer compiler.RemoveCode(stored)
	if !bytes.Equal(stored, checksum) {
		return fmt.Errorf("Wasm checksum changed during compilation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(staged, destination)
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
