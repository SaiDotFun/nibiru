//go:build cgo

package archive

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	dbm "github.com/cometbft/cometbft-db"
)

const (
	formatVersion   = 2
	manifestFile    = "manifest.json"
	maxFrames       = 1024
	maxManifestSize = 128 << 10
)

type sourceRange struct {
	Version   int    `json:"version"`
	ChainID   string `json:"chain_id"`
	First     int64  `json:"first"`
	Last      int64  `json:"last"`
	FirstHash string `json:"first_hash"`
	LastHash  string `json:"last_hash"`
}

type manifest struct {
	sourceRange
	// Entry i covers the file named after height First + i*FrameHeights.
	SHA256 []string `json:"sha256"`
}

func identify(db dbm.DB, first, last int64) (sourceRange, error) {
	var s sourceRange
	if db == nil {
		return s, errors.New("missing archive source")
	}
	if first <= 0 || last < first || last-first >= maxFrames*FrameHeights {
		return s, fmt.Errorf("invalid archive range %d..%d", first, last)
	}
	s.Version, s.First, s.Last = formatVersion, first, last
	for _, height := range []int64{first, last} {
		raw, err := db.Get(metaKey(height))
		if err != nil {
			return s, err
		}
		m, err := parseMeta(raw, height)
		if err != nil {
			return s, err
		}
		if m.Header.ChainID == "" || len(m.BlockID.Hash) != sha256.Size {
			return s, fmt.Errorf("missing chain ID or invalid block hash at height %d", height)
		}
		if height == first {
			s.ChainID = m.Header.ChainID
			s.FirstHash = hex.EncodeToString(m.BlockID.Hash)
		}
		if s.ChainID != m.Header.ChainID {
			return s, fmt.Errorf("archive range spans multiple chains")
		}
		s.LastHash = hex.EncodeToString(m.BlockID.Hash)
	}
	return s, nil
}

func framePath(dir string, start int64) string {
	return filepath.Join(dir, fmt.Sprintf("%d.frame", start))
}

func checksum(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// Convert archives [first,last] from a stable block store copy into a dedicated,
// existing directory. Only one writer may use dir. Use one directory per range
// of up to 1024 frames. The caller retains the database and all its records.
//
// The manifest publishes the whole range. After interruption, retry with the
// same arguments. Complete frames are verified again without recompressing.
func Convert(ctx context.Context, db dbm.DB, dir string, first, last int64) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	source, err := identify(db, first, last)
	if err != nil {
		return err
	}
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	path := filepath.Join(dir, manifestFile)
	prior, err := readLimited(path, maxManifestSize)
	published := err == nil
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}

	m := manifest{sourceRange: source}
	for i := int64(0); i <= (last-first)/FrameHeights; i++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		start := first + i*FrameHeights
		end := start + min(last-start, FrameHeights-1)
		name := framePath(dir, start)
		data, err := readLimited(name, MaxEncodedSize)
		if !published && errors.Is(err, os.ErrNotExist) {
			data, err = EncodeFrame(db, start, end)
			if err != nil {
				return err
			}
			if err := publish(name, data); err != nil {
				return err
			}
			data, err = readLimited(name, MaxEncodedSize)
		}
		if err != nil {
			return err
		}
		if err := VerifyFrame(db, source.ChainID, start, end, data); err != nil {
			return fmt.Errorf("verify %s: %w", name, err)
		}
		m.SHA256 = append(m.SHA256, checksum(data))
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if published {
		if !bytes.Equal(prior, body) {
			return fmt.Errorf("published archive does not match source range")
		}
		return d.Sync()
	}
	// Make every frame name durable before publishing the manifest.
	if err := d.Sync(); err != nil {
		return err
	}
	if err := publish(path, body); err != nil {
		return err
	}
	return d.Sync()
}

// Open verifies every record against the intact source copy. Matching block
// hashes alone cannot identify a replica's observed commits. The database
// and archive directory must remain unchanged while the reader is open.
func Open(db dbm.DB, dir string) (dbm.DB, error) {
	body, err := readLimited(filepath.Join(dir, manifestFile), maxManifestSize)
	if err != nil {
		return nil, err
	}
	var m manifest
	if err := json.Unmarshal(body, &m); err != nil {
		return nil, err
	}
	source, err := identify(db, m.First, m.Last)
	if err != nil {
		return nil, err
	}
	if m.Version != formatVersion {
		return nil, fmt.Errorf("unsupported archive version %d, rebuild in a fresh directory", m.Version)
	}
	if source != m.sourceRange || int64(len(m.SHA256)) != (m.Last-m.First)/FrameHeights+1 {
		return nil, fmt.Errorf("invalid archive manifest or mismatched source")
	}
	load := func(start int64) ([]byte, error) {
		data, err := readLimited(framePath(dir, start), MaxEncodedSize)
		if err != nil {
			return nil, err
		}
		if checksum(data) != m.SHA256[(start-m.First)/FrameHeights] {
			return nil, fmt.Errorf("archive checksum mismatch at height %d", start)
		}
		return data, nil
	}
	for i := range m.SHA256 {
		start := m.First + int64(i)*FrameHeights
		end := start + min(m.Last-start, FrameHeights-1)
		data, err := load(start)
		if err != nil {
			return nil, err
		}
		if err := VerifyFrame(db, m.ChainID, start, end, data); err != nil {
			return nil, fmt.Errorf("verify frame at %d: %w", start, err)
		}
	}
	return NewReader(db, m.First, m.Last, load)
}

func readLimited(path string, limit int64) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > limit {
		return nil, fmt.Errorf("invalid archive file %s", path)
	}
	data := make([]byte, info.Size())
	_, err = io.ReadFull(f, data)
	return data, err
}

// Link only complete files into place and never replace an existing file.
func publish(path string, data []byte) error {
	tmp, err := os.CreateTemp(filepath.Dir(path), ".archive-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.Write(data)
	if err := errors.Join(err, tmp.Sync(), tmp.Close()); err != nil {
		return err
	}
	return os.Link(tmp.Name(), path)
}
