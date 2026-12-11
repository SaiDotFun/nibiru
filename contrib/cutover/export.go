package cutover

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"unicode/utf8"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/iavl"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
)

type header struct {
	Type    string   `json:"type"`
	Version int      `json:"version"`
	Height  int64    `json:"height"`
	Stores  []string `json:"stores"`
}

type entry struct {
	Type  string `json:"type"`
	Store string `json:"store"`
	Key   string `json:"key"`
	Value string `json:"value"`
}

type footer struct {
	Type    string `json:"type"`
	Entries uint64 `json:"entries"`
	SHA256  string `json:"sha256"`
}

// Export writes the selected IAVL stores at a positive, committed height.
// The caller supplies a loaded multistore and must keep it quiescent during export.
// If Export returns an error, discard any output already written.
func Export(w io.Writer, source *rootmulti.Store, height int64, stores []string) error {
	if height <= 0 {
		return fmt.Errorf("cutover export requires a positive committed height, got %d", height)
	}
	if len(stores) == 0 {
		return errors.New("cutover export requires at least one store name")
	}

	commit, err := source.GetCommitInfo(height)
	if err != nil {
		return fmt.Errorf("open committed height %d: %w", height, err)
	}
	committedStores := make(map[string]int64, len(commit.StoreInfos))
	for _, store := range commit.StoreInfos {
		committedStores[store.Name] = store.CommitId.Version
	}

	names := slices.Clone(stores)
	slices.Sort(names)
	snapshots := make([]*iavl.Store, len(names))
	for i, name := range names {
		if name == "" || !utf8.ValidString(name) {
			return fmt.Errorf("invalid store name %q", name)
		}
		if i > 0 && names[i-1] == name {
			return fmt.Errorf("duplicate store name %q", name)
		}
		if committedStores[name] != height {
			return fmt.Errorf("store %q has no commit at height %d", name, height)
		}
		store, ok := source.GetStoreByName(name).(*iavl.Store)
		if !ok {
			return fmt.Errorf("store %q is not mounted as IAVL", name)
		}
		snapshots[i], err = store.GetImmutable(height)
		if err != nil {
			return fmt.Errorf("open store %q at height %d: %w", name, height, err)
		}
	}

	digest := sha256.New()
	// MultiWriter also turns a short write into an error.
	enc := json.NewEncoder(io.MultiWriter(w, digest))
	if err := enc.Encode(header{"header", 1, height, names}); err != nil {
		return fmt.Errorf("write export header: %w", err)
	}

	var count uint64
	for i, name := range names {
		n, err := writeEntries(enc, name, snapshots[i])
		if err != nil {
			return fmt.Errorf("export store %q at height %d: %w", name, height, err)
		}
		count += n
	}

	sum := hex.EncodeToString(digest.Sum(nil))
	if err := enc.Encode(footer{"footer", count, sum}); err != nil {
		return fmt.Errorf("write export footer: %w", err)
	}
	return nil
}

func writeEntries(enc *json.Encoder, name string, store *iavl.Store) (count uint64, err error) {
	iter := store.Iterator(nil, nil)
	defer func() {
		if closeErr := iter.Close(); err == nil {
			err = closeErr
		}
	}()

	for ; iter.Valid(); iter.Next() {
		record := entry{
			Type:  "entry",
			Store: name,
			Key:   base64.StdEncoding.EncodeToString(iter.Key()),
			Value: base64.StdEncoding.EncodeToString(iter.Value()),
		}
		if err := enc.Encode(record); err != nil {
			return count, fmt.Errorf("write export entry: %w", err)
		}
		count++
	}
	return count, iter.Error()
}
