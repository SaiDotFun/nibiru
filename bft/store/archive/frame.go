//go:build cgo

// Package archive serves historical metadata, parts and commits from Zstd
// frames alongside an intact, immutable block store.
package archive

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"hash/crc32"

	"github.com/DataDog/zstd"
	dbm "github.com/cometbft/cometbft-db"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/bft/types"
)

const (
	FrameHeights = 32
	// Reject oversized ranges before publishing them. Leave them in Pebble.
	MaxDecodedSize = 32 << 20
	MaxEncodedSize = 32 << 20

	// The prefix gives the decoded size and CRC32, both little-endian uint32.
	headerSize = 8
	// An absent commit differs from an empty encoded value.
	absent = ^uint32(0)
)

func metaKey(height int64) []byte {
	return fmt.Appendf(nil, "H:%d", height)
}

func parseMeta(raw []byte, height int64) (*cmtproto.BlockMeta, error) {
	var meta cmtproto.BlockMeta
	if err := meta.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("decode metadata at %d: %w", height, err)
	}
	total := meta.BlockID.PartSetHeader.Total
	if meta.Header.Height != height || total == 0 || total > types.MaxBlockPartsCount {
		return nil, fmt.Errorf("invalid metadata at %d: height %d, parts %d", height, meta.Header.Height, total)
	}
	return &meta, nil
}

// Each height stores the original length-prefixed metadata followed by its
// length-prefixed parts in index order. The metadata supplies the part count.
// Version 2 appends two optional commit records after those parts.
func walkFrame(chainID string, first, last int64, next func(key []byte, optional bool) ([]byte, error)) error {
	if first < 1 || last < first || last-first >= FrameHeights {
		return fmt.Errorf("invalid frame range %d..%d", first, last)
	}
	for offset := int64(0); offset <= last-first; offset++ {
		h := first + offset
		raw, err := next(metaKey(h), false)
		if err != nil {
			return err
		}
		meta, err := parseMeta(raw, h)
		if err != nil {
			return err
		}
		if chainID == "" {
			chainID = meta.Header.ChainID
		}
		if chainID == "" || meta.Header.ChainID != chainID {
			return fmt.Errorf("unexpected chain ID at H:%d", h)
		}
		for i := range meta.BlockID.PartSetHeader.Total {
			if _, err := next(fmt.Appendf(nil, "P:%d:%d", h, i), false); err != nil {
				return err
			}
		}
		// Saving block h writes its canonical last commit at C:h-1. The
		// locally observed commit SC:h may later differ from C:h.
		if _, err := next(fmt.Appendf(nil, "C:%d", h-1), true); err != nil {
			return err
		}
		if _, err := next(fmt.Appendf(nil, "SC:%d", h), true); err != nil {
			return err
		}
	}
	return nil
}

// EncodeFrame reads a closed copy of a block store over [first, last].
func EncodeFrame(db dbm.DB, first, last int64) ([]byte, error) {
	var raw []byte
	err := walkFrame("", first, last, func(key []byte, optional bool) ([]byte, error) {
		value, err := db.Get(key)
		if err != nil {
			return nil, fmt.Errorf("read %s: %w", key, err)
		}
		if !optional && len(value) == 0 {
			return nil, fmt.Errorf("missing record %s", key)
		}
		if len(value) > MaxDecodedSize-len(raw)-4 {
			return nil, fmt.Errorf("frame exceeds %d decoded bytes at %s", MaxDecodedSize, key)
		}
		if value == nil {
			raw = binary.LittleEndian.AppendUint32(raw, absent)
			return nil, nil
		}
		raw = binary.LittleEndian.AppendUint32(raw, uint32(len(value)))
		raw = append(raw, value...)
		return value, nil
	})
	if err != nil {
		return nil, err
	}
	compressed, err := zstd.CompressLevel(nil, raw, 6)
	if err != nil {
		return nil, err
	}
	if len(compressed) > MaxEncodedSize-headerSize {
		return nil, fmt.Errorf("frame exceeds %d encoded bytes", MaxEncodedSize)
	}
	frame := make([]byte, headerSize, headerSize+len(compressed))
	binary.LittleEndian.PutUint32(frame, uint32(len(raw)))
	binary.LittleEndian.PutUint32(frame[4:], crc32.ChecksumIEEE(raw))
	return append(frame, compressed...), nil
}

func decodeFrame(chainID string, first, last int64, encoded []byte) (map[string][]byte, error) {
	if len(encoded) <= headerSize || len(encoded) > MaxEncodedSize {
		return nil, fmt.Errorf("invalid encoded frame size %d", len(encoded))
	}
	size := binary.LittleEndian.Uint32(encoded)
	if size == 0 || size > MaxDecodedSize {
		return nil, fmt.Errorf("invalid decoded frame size %d", size)
	}
	raw := make([]byte, size)
	n, err := zstd.DecompressInto(raw, encoded[headerSize:])
	if err != nil {
		return nil, fmt.Errorf("decompress frame: %w", err)
	}
	if n != len(raw) || crc32.ChecksumIEEE(raw) != binary.LittleEndian.Uint32(encoded[4:]) {
		return nil, fmt.Errorf("frame length or checksum mismatch")
	}
	records := make(map[string][]byte)
	err = walkFrame(chainID, first, last, func(key []byte, optional bool) ([]byte, error) {
		if len(raw) < 4 {
			return nil, fmt.Errorf("missing length for %s", key)
		}
		length := binary.LittleEndian.Uint32(raw)
		raw = raw[4:]
		if optional && length == absent {
			records[string(key)] = nil
			return nil, nil
		}
		if (!optional && length == 0) || length > uint32(len(raw)) {
			return nil, fmt.Errorf("invalid record length %d for %s", length, key)
		}
		value := raw[:length:length]
		raw = raw[length:]
		records[string(key)] = value
		return value, nil
	})
	if err != nil {
		return nil, err
	}
	if len(raw) != 0 {
		return nil, fmt.Errorf("trailing frame data after height %d", last)
	}
	return records, nil
}

// VerifyFrame checks metadata against chainID and every record against the source.
func VerifyFrame(db dbm.DB, chainID string, first, last int64, encoded []byte) error {
	records, err := decodeFrame(chainID, first, last, encoded)
	if err != nil {
		return err
	}
	for key, value := range records {
		src, err := db.Get([]byte(key))
		if err != nil {
			return fmt.Errorf("verify %s: %w", key, err)
		}
		if (src == nil) != (value == nil) || !bytes.Equal(src, value) {
			return fmt.Errorf("source mismatch for %s", key)
		}
	}
	return nil
}
