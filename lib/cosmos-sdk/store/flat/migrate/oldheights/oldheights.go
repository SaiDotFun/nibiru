// Package oldheights audits stopped databases. It never grants deletion permission.
package oldheights

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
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
	ref := rootmulti.NewStore(old, log.NewNopLogger())
	info, err := ref.GetCommitInfo(last)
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
	keys := map[string]*types.KVStoreKey{}
	for _, s := range info.StoreInfos {
		if s.Name == "" || keys[s.Name] != nil {
			return r, errors.New("invalid frozen store layout")
		}
		keys[s.Name] = types.NewKVStoreKey(s.Name)
	}
	if r.Promised <= last {
		r.ProofRange = []int64{r.Promised, last}
		r.Blockers = append(r.Blockers, "resolve retained IAVL proof obligations")
		if r.Published <= last {
			ref.SetLazyLoading(true)
			ref.SetIAVLDisableFastNode(true)
			for _, key := range keys {
				ref.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
			}
			if err := ref.LoadLatestVersion(); err != nil {
				return r, err
			}
		}
	}
	for h := r.Tip; h >= r.Published; h-- {
		if err := ctx.Err(); err != nil {
			return r, err
		}
		if err := verify(db, ref, keys, h, last); err != nil {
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

func verify(db *pebble.DB, ref *rootmulti.Store, keys map[string]*types.KVStoreKey, h, last int64) (err error) {
	raw, c, err := db.Get(history.CommitInfoKey(h))
	if err != nil {
		return err
	}
	var info types.CommitInfo
	err = info.Unmarshal(raw)
	c.Close()
	if err != nil {
		return err
	}
	if info.Version != h || len(info.StoreInfos) == 0 {
		return errors.New("invalid commit metadata")
	}
	reader, err := history.NewReader(db, h)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, reader.Close()) }()
	// This rehearsal has no store upgrades after import. A changed layout
	// needs a separate reference before the audit can cover it.
	if h >= last {
		seen := make(map[string]bool, len(keys))
		for _, s := range info.StoreInfos {
			if keys[s.Name] == nil || seen[s.Name] {
				return errors.New("unexpected or duplicate flat store")
			}
			seen[s.Name] = true
		}
		if len(seen) != len(keys) {
			return errors.New("incomplete flat store layout")
		}
	}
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
		return nil
	}
	source, err := ref.GetCommitInfo(h)
	if err != nil {
		return err
	}
	if !source.Timestamp.Equal(info.Timestamp) || (h < last && !bytes.Equal(source.Hash(), info.Hash())) {
		return errors.New("historical commit metadata mismatch")
	}
	for _, s := range source.StoreInfos {
		key := keys[s.Name]
		if key == nil {
			return fmt.Errorf("cannot verify retired store %s", s.Name)
		}
		view, err := ref.GetCommitKVStore(key).(*iavl.Store).GetImmutable(h)
		if err != nil {
			return err
		}
		if err := compare(reader, s.Name, view); err != nil {
			return fmt.Errorf("%s: %w", s.Name, err)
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
