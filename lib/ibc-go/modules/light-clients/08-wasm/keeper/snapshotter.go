package keeper

import (
	"bytes"
	"encoding/hex"
	"fmt"
	"io"

	sdkioerrors "cosmossdk.io/errors"

	snapshot "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"

	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/internal/ibcwasm"
	"github.com/NibiruChain/nibiru/v2/lib/ibc-go/modules/light-clients/08-wasm/types"
)

var _ snapshot.ExtensionSnapshotter = &WasmSnapshotter{}

// SnapshotFormat defines the default snapshot extension encoding format.
// SnapshotFormat 1 is gzipped wasm byte code for each item payload. No protobuf envelope, no metadata.
const SnapshotFormat = 1

// WasmSnapshotter implements the snapshot.ExtensionSnapshotter interface and is used to
// import and export state maintained within the wasmvm cache.
// NOTE: The following ExtensionSnapshotter has been adapted from CosmWasm's x/wasm:
// https://github.com/CosmWasm/wasmd/blob/v0.43.0/x/wasm/keeper/snapshotter.go
type WasmSnapshotter struct {
	cms    sdk.MultiStore
	keeper *Keeper
}

// NewWasmSnapshotter creates and returns a new snapshot.ExtensionSnapshotter implementation for the 08-wasm module.
func NewWasmSnapshotter(cms sdk.MultiStore, keeper *Keeper) snapshot.ExtensionSnapshotter {
	return &WasmSnapshotter{
		cms:    cms,
		keeper: keeper,
	}
}

// SnapshotName implements the snapshot.ExtensionSnapshotter interface.
// A unique name should be provided such that the implementation can be identified by the manager.
func (*WasmSnapshotter) SnapshotName() string {
	return types.ModuleName
}

// SnapshotFormat implements the snapshot.ExtensionSnapshotter interface.
// This is the default format used for encoding payloads when taking a snapshot.
func (*WasmSnapshotter) SnapshotFormat() uint32 {
	return SnapshotFormat
}

// SupportedFormats implements the snapshot.ExtensionSnapshotter interface.
// This defines a list of supported formats the snapshotter extension can restore from.
func (*WasmSnapshotter) SupportedFormats() []uint32 {
	return []uint32{SnapshotFormat}
}

// SnapshotExtension implements the snapshot.ExntensionSnapshotter interface.
// SnapshotExtension is used to write data payloads into the underlying protobuf stream from the 08-wasm module.
func (ws *WasmSnapshotter) SnapshotExtension(height uint64, payloadWriter snapshot.ExtensionPayloadWriter) error {
	cacheMS, err := ws.cms.CacheMultiStoreWithVersion(int64(height))
	if err != nil {
		return err
	}

	ctx := sdk.NewContext(cacheMS, tmproto.Header{}, false, nil)

	checksums, err := types.GetAllChecksums(ctx, ws.keeper.cdc)
	if err != nil {
		return err
	}

	for _, checksum := range checksums {
		wasmCode, err := ibcwasm.GetVM().GetCode(checksum)
		if err != nil {
			return err
		}

		compressedWasm, err := types.GzipIt(wasmCode)
		if err != nil {
			return err
		}

		if err = payloadWriter(compressedWasm); err != nil {
			return err
		}
	}

	return nil
}

// RestoreExtension implements the snapshot.ExtensionSnapshotter interface.
// RestoreExtension is used to read data from an existing extension state snapshot into the 08-wasm module.
// The payload reader returns io.EOF when it has reached the end of the extension state snapshot.
func (ws *WasmSnapshotter) RestoreExtension(height uint64, format uint32, payloadReader snapshot.ExtensionPayloadReader) error {
	if format != ws.SnapshotFormat() {
		return sdkioerrors.Wrapf(snapshot.ErrUnknownFormat, "expected %d, got %d", ws.SnapshotFormat(), format)
	}

	ctx := sdk.NewContext(ws.cms, tmproto.Header{Height: int64(height)}, false, nil)
	checksums, err := types.GetAllChecksums(ctx, ws.keeper.cdc)
	if err != nil {
		return err
	}
	// Only bytes received in this snapshot count, even if the VM already has code.
	received := make(map[string]bool, len(checksums))
	for _, checksum := range checksums {
		received[string(checksum)] = false
	}
	missing := len(received)
	for {
		payload, err := payloadReader()
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
		if !types.IsGzip(payload) {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, sdkioerrors.Wrap(types.ErrInvalidData, "expected wasm code is not gzip format"))
		}
		code, err := types.Uncompress(payload, types.MaxWasmByteSize())
		if err != nil {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, sdkioerrors.Wrap(err, "failed to uncompress wasm code"))
		}
		hash, err := types.CreateChecksum(code)
		if err != nil {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, sdkioerrors.Wrap(err, "invalid wasm code"))
		}
		seen, expected := received[string(hash)]
		if !expected {
			return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, sdkioerrors.Wrapf(types.ErrInvalidData, "unexpected 08-wasm code %x in snapshot", []byte(hash)))
		}
		if seen {
			continue
		}

		stored, err := ibcwasm.GetVM().StoreCodeUnchecked(code)
		if err != nil {
			return sdkioerrors.Wrap(err, "failed to store wasm code")
		}
		if !bytes.Equal(stored, hash) {
			return sdkioerrors.Wrap(types.ErrInvalidData, "stored 08-wasm checksum differs from snapshot")
		}
		if err := ibcwasm.GetVM().Pin(stored); err != nil {
			return sdkioerrors.Wrapf(err, "failed to pin checksum: %s to in-memory cache", hex.EncodeToString(stored))
		}
		received[string(hash)] = true
		missing--
	}
	if missing != 0 {
		return fmt.Errorf("%w: %w", snapshot.ErrInvalidSnapshot, sdkioerrors.Wrapf(types.ErrInvalidData, "snapshot missing %d distinct 08-wasm binaries", missing))
	}
	return nil
}
