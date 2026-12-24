package multi

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// Adopt makes an imported database readable by publishing height as its latest
// commit. Call it once, after the import has written and verified every live
// record and summary. The stores are those with a summary record, so an empty
// store needs one too. It refuses a database that already has a commit.
//
// It returns the flat commit ID of the height. Store.LastCommitID reports the
// source's ID there instead, because the next header carries the source's hash.
func Adopt(db *pebble.DB, height int64, timestamp time.Time) (types.CommitID, error) {
	if height <= 0 {
		return types.CommitID{}, fmt.Errorf("adopt: invalid height %d", height)
	}
	latest, err := get(db, history.LatestKey())
	if err != nil {
		return types.CommitID{}, err
	}
	if latest != nil {
		return types.CommitID{}, errors.New("adopt: the database already has a commit")
	}
	source, err := readCommitInfo(db, SourceKey())
	if err != nil {
		return types.CommitID{}, fmt.Errorf("adopt: import source: %w", err)
	}
	if source == nil {
		return types.CommitID{}, errors.New("adopt: the database has no import")
	}
	if source.Version != height {
		return types.CommitID{}, fmt.Errorf(
			"adopt: the import has height %d, not %d", source.Version, height)
	}
	summaries, err := storedSummaries(db)
	if err != nil {
		return types.CommitID{}, err
	}
	if len(summaries) == 0 {
		return types.CommitID{}, errors.New("adopt: the database has no store summaries")
	}
	names := slices.Sorted(maps.Keys(summaries))
	info := newCommitInfo(height, names, summaries)
	info.Timestamp = timestamp

	batch := db.NewBatch()
	defer batch.Close()
	if err := putCommitInfo(batch, &info); err != nil {
		return types.CommitID{}, err
	}
	if err := batch.Commit(pebble.Sync); err != nil {
		return types.CommitID{}, err
	}
	return info.CommitID(), nil
}

// HandOff ends the time in which db followed a running IAVL store. source is the
// commit info of IAVL's last block. The Store then reports that block's IAVL ID
// until it commits the next one, whose header carries the IAVL hash. Call it
// with IAVL stopped, before loading a Store on db, and only after the journal's
// Ready has passed: HandOff cannot tell if the records are those of source. It
// is one synced batch and can be repeated.
func HandOff(db *pebble.DB, source *types.CommitInfo) error {
	latest, err := getHeight(db, history.LatestKey())
	if err != nil {
		return err
	}
	if latest == 0 || source.Version != latest {
		return fmt.Errorf("hand off: the copy is at height %d, IAVL at %d", latest, source.Version)
	}
	imported, err := readCommitInfo(db, SourceKey())
	if err != nil {
		return fmt.Errorf("hand off: import source: %w", err)
	}
	if imported == nil {
		return errors.New("hand off: the database has no import")
	}
	info, err := getCommitInfo(db, latest)
	if err != nil {
		return fmt.Errorf("hand off: %w", err)
	}
	var want, got []string
	for _, store := range info.StoreInfos {
		want = append(want, store.Name)
	}
	for _, store := range source.StoreInfos {
		// Older binaries also listed memory stores, which have no state.
		if store.CommitId.Version != 0 || len(store.CommitId.Hash) != 0 {
			got = append(got, store.Name)
		}
	}
	slices.Sort(got)
	if !slices.Equal(want, got) {
		return fmt.Errorf("hand off: the copy has stores %v, IAVL has %v", want, got)
	}

	value, err := source.Marshal()
	if err != nil {
		return err
	}
	batch := db.NewBatch()
	defer batch.Close()
	if err := batch.Set(SourceKey(), value, nil); err != nil {
		return err
	}
	if err := batch.Delete(ActiveKey(), nil); err != nil {
		return err
	}
	return batch.Commit(pebble.Sync)
}

// newCommitInfo hashes the named stores, which must be sorted. A name without
// a summary is an empty store.
func newCommitInfo(
	height int64, names []string, summaries map[string]lthash.Summary,
) types.CommitInfo {
	info := types.CommitInfo{Version: height}
	for _, name := range names {
		sum := summaries[name]
		hash := sum.Checksum()
		info.StoreInfos = append(info.StoreInfos, types.StoreInfo{
			Name:     name,
			CommitId: types.CommitID{Version: height, Hash: hash[:]},
		})
	}
	return info
}

// requireEmpty fails if db has flat records. Without a latest height they come
// from an import that was not adopted, and a new chain must not start on them.
func requireEmpty(db *pebble.DB) (err error) {
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSLive},
		UpperBound: []byte{flat.NSMeta + 1},
	})
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	if it.First() {
		return fmt.Errorf("the database has flat records but no committed height; "+
			"finish the import first (found key %x)", it.Key())
	}
	return it.Error()
}
