package keeper

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"
	"math"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	snapshot "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	wasmvm "github.com/NibiruChain/nibiru/v2/lib/wasmvm"

	"github.com/NibiruChain/nibiru/v2/x/wasm/ioutils"
	"github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var _ snapshot.ExtensionSnapshotter = &WasmSnapshotter{}

// SnapshotFormat format 1 is just gzipped wasm byte code for each item payload. No protobuf envelope, no metadata.
const SnapshotFormat = 1

type WasmSnapshotter struct {
	wasm *Keeper
	cms  sdk.MultiStore
}

func NewWasmSnapshotter(cms sdk.MultiStore, wasm *Keeper) *WasmSnapshotter {
	return &WasmSnapshotter{
		wasm: wasm,
		cms:  cms,
	}
}

func (ws *WasmSnapshotter) SnapshotName() string {
	return types.ModuleName
}

func (ws *WasmSnapshotter) SnapshotFormat() uint32 {
	return SnapshotFormat
}

func (ws *WasmSnapshotter) SupportedFormats() []uint32 {
	// If we support older formats, add them here and handle them in Restore
	return []uint32{SnapshotFormat}
}

func (ws *WasmSnapshotter) SnapshotExtension(height uint64, payloadWriter snapshot.ExtensionPayloadWriter) error {
	cacheMS, err := ws.cms.CacheMultiStoreWithVersion(int64(height))
	if err != nil {
		return err
	}

	ctx := sdk.NewContext(cacheMS, tmproto.Header{}, false, log.NewNopLogger())
	seenBefore := make(map[string]bool)
	var rerr error

	ws.wasm.IterateCodeInfos(ctx, func(id uint64, info types.CodeInfo) bool {
		// Many code ids may point to the same code hash... only sync it once
		hexHash := hex.EncodeToString(info.CodeHash)
		// if seenBefore, just skip this one and move to the next
		if seenBefore[hexHash] {
			return false
		}
		seenBefore[hexHash] = true

		// load code and abort on error
		wasmBytes, err := ws.wasm.GetByteCode(ctx, id)
		if err != nil {
			rerr = err
			return true
		}

		compressedWasm, err := ioutils.GzipIt(wasmBytes)
		if err != nil {
			rerr = err
			return true
		}

		err = payloadWriter(compressedWasm)
		if err != nil {
			rerr = err
			return true
		}

		return false
	})

	return rerr
}

func (ws *WasmSnapshotter) RestoreExtension(height uint64, format uint32, payloadReader snapshot.ExtensionPayloadReader) error {
	if format != SnapshotFormat {
		return snapshot.ErrUnknownFormat
	}
	ctx := sdk.NewContext(ws.cms, tmproto.Header{Height: int64(height)}, false, log.NewNopLogger())
	// SnapshotExtension emits one binary per unique checksum. Unpinned
	// contracts also need their bytes before a node can serve queries.
	received := make(map[string]bool)
	ws.wasm.IterateCodeInfos(ctx, func(_ uint64, info types.CodeInfo) bool {
		received[string(info.CodeHash)] = false
		return false
	})
	missing := len(received)
	for {
		payload, err := payloadReader()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !ioutils.IsGzip(payload) {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, types.ErrInvalid.Wrap("not a gzip"))
		}
		code, err := ioutils.Uncompress(payload, math.MaxInt64)
		if err != nil {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, types.ErrCreateFailed.Wrap(err.Error()))
		}
		hash, err := wasmvm.CreateChecksum(code)
		if err != nil {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, types.ErrInvalid.Wrap(err.Error()))
		}
		seen, expected := received[string(hash)]
		if !expected {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, types.ErrInvalid.Wrapf("unexpected Wasm code %x in snapshot", []byte(hash)))
		}
		if seen {
			continue
		}
		stored, err := ws.wasm.wasmVM.StoreCodeUnchecked(code)
		if err != nil {
			return types.ErrCreateFailed.Wrap(err.Error())
		}
		if !bytes.Equal(stored, hash) {
			return types.ErrInvalid.Wrap("stored Wasm checksum differs from snapshot")
		}
		received[string(hash)] = true
		missing--
	}
	if missing != 0 {
		return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, types.ErrInvalid.Wrapf("snapshot missing %d distinct Wasm binaries", missing))
	}
	return ws.wasm.InitializePinnedCodes(ctx)
}
