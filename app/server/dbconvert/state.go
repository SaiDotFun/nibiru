package dbconvert

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// state is the conversion journal in data/dbconvert.json. Directory contents
// decide which renames are done; the journal says which copies can be trusted.
type state struct {
	// CleanStop is set when a node that ran on the converted databases has
	// shut down in order. It lets the next start remove the originals.
	CleanStop bool              `json:"clean_stop"`
	Databases map[string]*entry `json:"databases"`

	path string
}

type entry struct {
	// Source fingerprints the GoLevelDB files the copy was made from.
	Source   string `json:"source"`
	Verified bool   `json:"verified"`
	Records  uint64 `json:"records,omitempty"`
	SHA256   string `json:"sha256,omitempty"`
}

func statePath(home string) string { return filepath.Join(home, "data", "dbconvert.json") }

// loadState reads the journal. found is false when no conversion is recorded.
func loadState(home string) (st *state, found bool, err error) {
	st = &state{Databases: map[string]*entry{}, path: statePath(home)}
	body, err := os.ReadFile(st.path)
	if errors.Is(err, fs.ErrNotExist) {
		return st, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(body, st); err != nil {
		return nil, false, fmt.Errorf("read %s: %w", st.path, err)
	}
	return st, true, nil
}

func (st *state) save() error {
	body, err := json.MarshalIndent(st, "", "  ")
	if err != nil {
		return err
	}
	return writeFileAtomic(st.path, body, 0o600)
}

// writeFileAtomic replaces path so that a crash leaves the old or new content.
func writeFileAtomic(path string, body []byte, perm fs.FileMode) error {
	tmp := path + ".tmp"
	file, err := os.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, perm)
	if err != nil {
		return err
	}
	_, err = file.Write(body)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	if err := os.Rename(tmp, path); err != nil {
		return err
	}
	return syncDir(filepath.Dir(path))
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	return errors.Join(d.Sync(), d.Close())
}

// fingerprint identifies the exact files of a database, so that a copy is
// reused only while its source is unchanged.
func fingerprint(dir string) (sum string, size uint64, err error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", 0, err
	}
	hash := sha256.New()
	for _, e := range entries {
		if e.Name() == "LOCK" || strings.HasPrefix(e.Name(), "LOG") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			return "", 0, err
		}
		fmt.Fprintf(hash, "%q %d %d\n", e.Name(), info.Size(), info.ModTime().UnixNano())
		size += uint64(info.Size())
	}
	return hex.EncodeToString(hash.Sum(nil)), size, nil
}
