// Package flatswitch moves a node from IAVL to the flat store at one height.
//
// The switch height U is the first block that runs on the flat store. The node
// runs through U-1 on IAVL while a flat copy follows it. A Gate stops it there.
// At the next start Finish brings the copy to U-1, checks it, and last of all
// writes the switch record. Until the record is durable the node belongs to
// IAVL, and from then on to the flat store:
//
//	IAVL at        record   Choose
//	below U-1      no       IAVL
//	U-1            no       Finish, again after any crash
//	U-1            yes      Flat
//	U or above     either   an error, because the Gate was not in place
//
// Nothing here runs unless a caller passes a switch height.
package flatswitch

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"runtime"

	"github.com/cockroachdb/pebble"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/journal"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

var (
	// ErrNotReady means the copy cannot be used. Delete it, import
	// the stopped IAVL store at U-1, and call Finish again.
	ErrNotReady = errors.New("flatswitch: the flat copy cannot take over")
	// ErrPassed means IAVL has committed a block that belongs to the flat store.
	ErrPassed = errors.New("flatswitch: the IAVL store is past the switch height")
)

// recordKey holds U as uint64 BE. It is the only thing that decides which store
// owns the node.
func recordKey() []byte { return flat.MetaKey("switch/height") }

// Side is the store that a starting node must use.
type Side int

const (
	// IAVL runs the node, behind a Gate if a switch height is set.
	IAVL Side = iota + 1
	// Pending means IAVL is at U-1: call Finish before running a block.
	Pending
	// Flat runs the node. IAVL must stay closed to writes for good.
	Flat
)

// Choose decides at startup. recorded comes from Recorded, height is the
// configured U or 0, and source is the last height of the IAVL store. A record
// counts even if the configuration no longer names a height.
func Choose(recorded, height, source int64) (Side, error) {
	switch {
	case recorded != 0 && height != 0 && recorded != height:
		return 0, fmt.Errorf("flatswitch: the node switched at %d, the configuration says %d", recorded, height)
	case recorded != 0 && source >= recorded, height != 0 && source >= height:
		return 0, fmt.Errorf("%w: it is at %d, the flat store starts at %d", ErrPassed, source, max(recorded, height))
	case recorded != 0:
		return Flat, nil
	case height != 0 && source == height-1:
		return Pending, nil
	}
	return IAVL, nil
}

// Recorded returns the U of a finished switch, or 0. Every start of a node that
// has a flat database must ask, also without a configured height.
func Recorded(db pebble.Reader) (int64, error) { return readHeight(db, recordKey()) }

func readHeight(db pebble.Reader, key []byte) (int64, error) {
	value, closer, err := db.Get(key)
	if errors.Is(err, pebble.ErrNotFound) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	defer closer.Close()
	if len(value) != 8 || value[0]&0x80 != 0 {
		return 0, fmt.Errorf("%w: height record %q", flat.ErrCorrupt, key)
	}
	return int64(binary.BigEndian.Uint64(value)), nil
}

// Check verifies the copy while it follows the node, so that Finish has only the
// last blocks left to check. The first call reads every record of a checkpoint in
// dir, which should be on the database's file system. Later calls read what the
// blocks since then changed. It returns the height it checked.
func Check(ctx context.Context, db *pebble.DB, dir string, workers int) (int64, error) {
	mark, err := verify.Load(db)
	if err == nil {
		err = mark.Advance(ctx, db)
	}
	if errors.Is(err, verify.ErrNoMark) {
		if mark, err = verify.Checkpoint(ctx, db, dir, workers); err == nil {
			err = mark.Advance(ctx, db)
		}
	}
	if err != nil {
		return 0, err
	}
	return mark.Height, mark.Save(db)
}

// checkStopped checks a copy that nothing writes to at its last commit, height.
// Without a mark from Check it reads every record.
func checkStopped(ctx context.Context, db *pebble.DB, height int64) error {
	mark, err := verify.Load(db)
	if err == nil {
		err = mark.Advance(ctx, db)
	}
	if errors.Is(err, verify.ErrNoMark) {
		mark, err = verify.Check(ctx, db, runtime.GOMAXPROCS(0))
	}
	if err != nil {
		return err
	}
	// The check compares the hashes. The store's own LastCommitID may still be
	// the IAVL one, so only the height can be compared here.
	if mark.Height != height {
		return fmt.Errorf("%w: checked height %d, the copy is at %d", flat.ErrCorrupt, mark.Height, height)
	}
	return nil
}

// Source is the stopped IAVL store.
type Source interface {
	LastCommitID() types.CommitID
	GetCommitInfo(height int64) (*types.CommitInfo, error)
}

// Copy is the flat copy of a stopped node.
type Copy struct {
	DB       *pebble.DB
	Store    *multi.Store // loaded on DB at its latest height
	Journal  *journal.Journal
	Keys     []types.StoreKey // persistent stores
	Imported types.CommitID   // the source's commit that the copy started from

	// Check, if set, is asked once the copy is complete at height, the last one
	// before the switch. Finish returns its error unchanged and does not switch.
	// It runs again when Finish is repeated.
	Check func(ctx context.Context, height int64) error
}

// Finish makes the flat store own the node from height on. IAVL must be at
// height-1 and no block may run meanwhile. Finish can be repeated after a crash
// or an error. Afterwards close c.Store and load a new one, which reports
// height-1 with the IAVL app hash until the first flat block commits.
func Finish(ctx context.Context, c Copy, source Source, height int64) error {
	last := source.LastCommitID()
	recorded, err := Recorded(c.DB)
	if err != nil {
		return err
	}
	side, err := Choose(recorded, height, last.Version)
	if err != nil || side == Flat {
		return err
	}
	if side != Pending {
		return fmt.Errorf("flatswitch: IAVL is at %d, the switch needs %d", last.Version, height-1)
	}
	info, err := source.GetCommitInfo(last.Version)
	if err != nil {
		return err
	}
	if !bytes.Equal(info.Hash(), last.Hash) {
		return fmt.Errorf("flatswitch: commit info of height %d has another app hash than the store", last.Version)
	}
	if err := prepare(ctx, c, last); err != nil {
		for _, unusable := range []error{journal.ErrGap, journal.ErrConflict, journal.ErrFull, flat.ErrCorrupt} {
			if errors.Is(err, unusable) {
				return fmt.Errorf("%w: %w", ErrNotReady, err)
			}
		}
		return err
	}
	if c.Check != nil {
		if err := c.Check(ctx, last.Version); err != nil {
			return err
		}
	}
	// The app reports the source's hash until block height commits, because that
	// block's header carries it. HandOff alone decides nothing: after a crash here
	// the node still belongs to IAVL, and Finish does both steps again.
	if err := multi.HandOff(c.DB, info); err != nil {
		return err
	}
	return c.DB.Set(recordKey(), binary.BigEndian.AppendUint64(nil, uint64(height)), pebble.Sync)
}

// prepare brings the copy to the source's last commit and checks it.
func prepare(ctx context.Context, c Copy, last types.CommitID) error {
	// A copy imported from the stopped source needs no journal, and an old one may
	// have a gap. Ready compares the app hashes.
	if c.Imported.Version != last.Version {
		if err := c.Journal.Recover(last, c.Imported, c.Store.LastCommitID().Version); err != nil {
			return err
		}
	}
	replayer := journal.NewReplayer(c.Journal, c.Store, c.Keys, c.Imported)
	if c.Store.LastCommitID().Version < last.Version {
		if _, err := replayer.CatchUp(ctx); err != nil {
			return err
		}
	}
	if err := replayer.Ready(last); err != nil {
		return err
	}
	return checkStopped(ctx, c.DB, last.Version)
}
