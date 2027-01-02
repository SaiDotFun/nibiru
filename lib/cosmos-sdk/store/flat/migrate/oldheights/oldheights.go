// Package oldheights audits stopped databases. It never grants deletion permission.
package oldheights

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/backfill"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/iavl"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type Report struct {
	Tip, LastIAVL, Promised, Published, Verified int64
	NeedsIAVL, ProofRange                        []int64
	ReadersAndWorkers, Recovery                  string
	Blockers                                     []string
}

// Check scans every promised, published height from the tip back to the first
// gap. This is deliberately expensive. Both databases must remain stopped.
func Check(ctx context.Context, db *pebble.DB, old dbm.DB) (Report, error) {
	var r Report
	src, err := takenOverFrom(db)
	if err != nil {
		return r, err
	}
	last := rootmulti.GetLatestVersion(old)
	ref := frozen{old, rootmulti.NewStore(old, log.NewNopLogger()), make(map[string]*iavl.Store)}
	info, err := ref.commits.GetCommitInfo(last)
	if err != nil {
		return r, err
	}
	if last <= 0 || last != src.Version || !bytes.Equal(info.Hash(), src.Hash()) {
		return r, errors.New("wrong frozen application.db")
	}
	active, c, err := db.Get(multi.ActiveKey())
	if err != nil {
		return r, fmt.Errorf("first flat commit: %w", err)
	}
	ok := len(active) == 8 && binary.BigEndian.Uint64(active) == uint64(last)+1
	c.Close()
	cov, err := history.ReadCoverage(db)
	if err != nil {
		return r, err
	}
	if !ok || cov.Tip <= last {
		return r, errors.New("invalid first flat height")
	}
	cutoff, err := prune.Cutoff(db)
	if err != nil {
		return r, err
	}
	oldest, found, err := backfill.Oldest(db)
	if err != nil {
		return r, err
	}
	if !found || oldest < 1 || oldest > last {
		return r, errors.New("missing or inconsistent import coverage")
	}
	r = Report{Tip: cov.Tip, LastIAVL: last, Promised: max(1, cutoff), Published: cov.Oldest,
		ReadersAndWorkers: "external handles unknown", Recovery: "independent restore unverified",
		Blockers: []string{"confirm reader and worker shutdown", "demonstrate recovery without application.db"}}
	if r.Promised <= last {
		r.ProofRange = []int64{r.Promised, last}
		r.Blockers = append(r.Blockers, "resolve retained IAVL proof obligations")
	}
	stores, err := recordStores(db)
	if err != nil {
		return r, err
	}
	for h := r.Tip; h >= r.Published; h-- {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if err := ref.checkHeight(ctx, db, h, last, r.Tip, stores); err != nil {
			r.Blockers = append(r.Blockers, fmt.Sprintf("height %d: %v", h, err))
			break
		}
		r.Verified = h
	}
	if r.Promised <= last && (r.Verified == 0 || r.Verified > r.Promised) {
		end := last
		if r.Verified > 0 {
			end = min(last, r.Verified-1)
		}
		r.NeedsIAVL = []int64{r.Promised, end}
		r.Blockers = append(r.Blockers, "retained values lack continuous verification")
	}
	return r, nil
}

type frozen struct {
	db      dbm.DB
	commits *rootmulti.Store
	trees   map[string]*iavl.Store
}

func readCommit(db pebble.Reader, h int64) (types.CommitInfo, error) {
	var info types.CommitInfo
	raw, c, err := db.Get(history.CommitInfoKey(h))
	if err != nil {
		return info, err
	}
	defer c.Close()
	if err := info.Unmarshal(raw); err != nil {
		return info, err
	}
	if info.Version != h || len(info.StoreInfos) == 0 {
		return info, errors.New("invalid commit metadata")
	}
	return info, nil
}

func (f frozen) checkHeight(ctx context.Context, db *pebble.DB, h, last, tip int64, stores []string) (err error) {
	info, err := readCommit(db, h)
	if err != nil {
		return err
	}
	names := make(map[string]bool, len(info.StoreInfos))
	for _, s := range info.StoreInfos {
		if h < last && s.CommitId.Version == 0 && len(s.CommitId.Hash) == 0 {
			continue
		}
		if s.Name == "" || names[s.Name] || s.CommitId.Version != h {
			return errors.New("invalid store layout")
		}
		names[s.Name] = true
	}
	if h == tip {
		// A scan of just the listed stores would miss live records omitted
		// from a damaged tip commit. Check the complete live namespace.
		_, err := verify.Check(ctx, db, 1)
		return err
	}
	reader, err := history.NewReader(db, h)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	if h > last {
		for _, s := range info.StoreInfos {
			sum, err := lthash.Scan(reader, s.Name)
			if err != nil {
				return err
			}
			hash := sum.Checksum()
			if !bytes.Equal(hash[:], s.CommitId.Hash) {
				return fmt.Errorf("%s checksum mismatch", s.Name)
			}
		}
		return checkUnlisted(reader, stores, names)
	}
	source, err := f.commits.GetCommitInfo(h)
	if err != nil {
		return err
	}
	if source.Version != h || !source.Timestamp.Equal(info.Timestamp) || (h < last && !bytes.Equal(source.Hash(), info.Hash())) {
		return errors.New("historical commit metadata mismatch")
	}
	seen := make(map[string]bool, len(names))
	for _, s := range source.StoreInfos {
		// Older commits may include memory stores with no IAVL tree.
		if s.CommitId.Version == 0 && len(s.CommitId.Hash) == 0 {
			continue
		}
		if !names[s.Name] || seen[s.Name] || s.CommitId.Version != h {
			return errors.New("historical store layout mismatch")
		}
		seen[s.Name] = true
		// Open a tree at the newest height that still lists it. A store
		// retired before the switch cannot be mounted at the import height.
		tree := f.trees[s.Name]
		if tree == nil {
			store := rootmulti.NewStore(f.db, log.NewNopLogger())
			store.SetLazyLoading(true)
			store.SetIAVLDisableFastNode(true)
			key := types.NewKVStoreKey(s.Name)
			store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
			// LoadVersion requires the entire export layout.
			if err := store.LoadVersionAndUpgrade(h, nil); err != nil {
				return fmt.Errorf("%s: %w", s.Name, err)
			}
			tree = store.GetCommitKVStore(key).(*iavl.Store)
			f.trees[s.Name] = tree
		}
		view, err := tree.GetImmutable(h)
		if err != nil {
			return err
		}
		if err := compare(reader, s.Name, view); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
		}
	}
	if len(seen) != len(names) {
		return errors.New("historical store layout mismatch")
	}
	return checkUnlisted(reader, stores, names)
}

// recordStores visits one key per store in each of the adjacent live and
// history namespaces. Retired stores may have only history records left.
func recordStores(db pebble.Reader) (_ []string, err error) {
	it, err := db.NewIter(&pebble.IterOptions{
		LowerBound: []byte{flat.NSLive}, UpperBound: []byte{flat.NSHistory + 1},
	})
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, it.Error(), it.Close()) }()
	names := map[string]bool{}
	for it.First(); it.Valid(); {
		key := it.Key()
		name, rest, err := flat.CutEscaped(key[1:])
		if err != nil {
			return nil, err
		}
		names[string(name)] = true
		end := bytes.Clone(key[:len(key)-len(rest)])
		end[len(end)-1]++ // the escaped store name ends in 0x01
		it.SeekGE(end)
	}
	return slices.Sorted(maps.Keys(names)), nil
}

func checkUnlisted(reader *history.Reader, stores []string, listed map[string]bool) error {
	for _, name := range stores {
		if listed[name] {
			continue
		}
		it, err := reader.Iterator(name, nil, nil, false)
		if err != nil {
			return err
		}
		found := it.Valid()
		if err := errors.Join(it.Error(), it.Close()); err != nil {
			return err
		}
		if found {
			return fmt.Errorf("%s: unlisted store has records", name)
		}
	}
	return nil
}

func compare(reader *history.Reader, name string, store types.KVStore) (err error) {
	a, err := reader.Iterator(name, nil, nil, false)
	if err != nil {
		return err
	}
	b := store.Iterator(nil, nil)
	defer func() { err = errors.Join(err, a.Error(), b.Error(), a.Close(), b.Close()) }()
	for ; a.Valid() && b.Valid(); a.Next() {
		if !bytes.Equal(a.Key(), b.Key()) || !bytes.Equal(a.Value(), b.Value()) {
			return errors.New("ordered values differ")
		}
		b.Next()
	}
	if a.Valid() != b.Valid() {
		return errors.New("different record counts")
	}
	return nil
}
func takenOverFrom(db pebble.Reader) (*types.CommitInfo, error) {
	raw, closer, err := db.Get(multi.SourceKey())
	if errors.Is(err, pebble.ErrNotFound) {
		return nil, errors.New("the flat store did not take over from an application.db")
	}
	if err != nil {
		return nil, err
	}
	defer closer.Close()
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return nil, fmt.Errorf("%w: import source: %w", flat.ErrCorrupt, err)
	}
	return &info, nil
}
