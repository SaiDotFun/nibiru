package api

import (
	"bytes"
	"context"
	"encoding/hex"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"
)

// ModuleCache builds artifacts in a private directory and publishes them to
// the linked compiler's active cache with a same-filesystem rename.
type ModuleCache struct {
	source Cache
	staged Cache
	dir    string
}

func NewModuleCache(ctx context.Context, source Cache) (*ModuleCache, error) {
	tmp, err := os.MkdirTemp(source.dataDir, ".wasm-compile-")
	if err != nil {
		return nil, err
	}
	staged, err := InitCache(tmp, "", 0, 0)
	if err != nil {
		_ = os.RemoveAll(tmp)
		return nil, err
	}
	cache := &ModuleCache{source: source, staged: staged}
	cache.dir, err = discoverModuleCacheDir(ctx, staged)
	if err != nil {
		cache.Close()
		return nil, err
	}
	if err := os.MkdirAll(filepath.Join(source.dataDir, cache.dir), 0o755); err != nil {
		cache.Close()
		return nil, err
	}
	return cache, nil
}

func (cache *ModuleCache) Close() {
	ReleaseCache(cache.staged)
	_ = os.RemoveAll(cache.staged.dataDir)
}

func (cache *ModuleCache) Path(checksum []byte) string {
	return filepath.Join(cache.source.dataDir, cache.dir, moduleFilename(checksum))
}

func (cache *ModuleCache) Compile(ctx context.Context, checksum []byte) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	wasm, err := GetCode(cache.source, checksum)
	if err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	stored, err := StoreCodeUnchecked(cache.staged, wasm)
	if err != nil {
		return err
	}
	defer func() {
		if err := RemoveCode(cache.staged, stored); err != nil {
			slog.Warn("could not remove staged Wasm code", "checksum", hex.EncodeToString(stored), "error", err)
		}
	}()
	if !bytes.Equal(stored, checksum) {
		return fmt.Errorf("Wasm checksum changed during compilation")
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	return os.Rename(filepath.Join(cache.staged.dataDir, cache.dir, moduleFilename(checksum)), cache.Path(checksum))
}

// The empty module reveals the linked library's compiler and CPU target rather
// than duplicating its versioning and hashing in Go.
func discoverModuleCacheDir(ctx context.Context, staged Cache) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", err
	}
	checksum, err := StoreCodeUnchecked(staged, []byte("\x00asm\x01\x00\x00\x00"))
	if err != nil {
		return "", err
	}
	name := moduleFilename(checksum)
	var dir string
	err = filepath.WalkDir(filepath.Join(staged.dataDir, "cache", "modules"), func(path string, entry fs.DirEntry, err error) error {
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
	if err := RemoveCode(staged, checksum); err != nil {
		return "", err
	}
	return filepath.Rel(staged.dataDir, dir)
}

func moduleFilename(checksum []byte) string {
	return hex.EncodeToString(checksum) + ".module"
}

func callWithModuleRepair(cache Cache, checksum []byte, call func() ([]byte, wvm.GasReport, error)) ([]byte, wvm.GasReport, error) {
	data, gas, err := call()
	// The older bundled FFI returns this specific error before creating an
	// instance or reporting gas. Guest errors must never replay a call.
	const deserializeError = "Error calling the VM: Cache error: Error deserializing module:"
	if err == nil || gas != (wvm.GasReport{}) || !strings.HasPrefix(err.Error(), deserializeError) {
		return data, gas, err
	}

	ctx := context.Background()
	stager, repairErr := NewModuleCache(ctx, cache)
	if repairErr != nil {
		return data, gas, fmt.Errorf("repair compiled Wasm: %w", repairErr)
	}
	defer stager.Close()
	if repairErr = stager.Compile(ctx, checksum); repairErr != nil {
		return data, gas, fmt.Errorf("repair compiled Wasm: %w", repairErr)
	}
	return call()
}
