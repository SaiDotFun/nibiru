package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/capture"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// differsFile exists once a comparison has found a wrong copy, and says what is
// wrong. It is not part of the copy, so a new import does not remove it: the
// cause can still be there. It refuses only the switch.
const differsFile = "flat-copy.differs"

// ComparisonMarked reports whether a comparison rejected this local copy.
func ComparisonMarked(dir string) (bool, error) { return exists(filepath.Join(dir, differsFile)) }

var errNotMarked = errors.New("cannot record that the flat copy is wrong")

// compareWhole shows that the complete copy of a stopped node equals IAVL at
// height, the last one before the switch.
func (s *Shadow) compareWhole(ctx context.Context, source dbm.DB, raw *pebble.DB, expected types.CommitID) error {
	height := expected.Version
	check, err := capture.NewBlockCheck(source, raw, nil)
	if err != nil {
		return err
	}
	atStep("comparing")
	started := time.Now()
	hash, counts, err := live.AuditAt(ctx, source, raw, expected, runtime.GOMAXPROCS(0), func(store string, count int64) {
		s.logger.Info("compared flat store with IAVL", "height", height, "store", store, "records", count, "elapsed", time.Since(started))
	})
	if differs(err) {
		return errors.Join(err, s.markDiffers(err))
	}
	if err != nil {
		return err
	}
	if err := prune.HoldComparison(raw, height); err != nil {
		return err
	}
	if err := prune.FinishComparison(raw, height, hash, counts); err != nil {
		return err
	}
	// Recorded only now: after a kill the next start compares everything again.
	if err := check.Start(height); err != nil {
		return err
	}
	if err := check.Whole(height); err != nil {
		return err
	}
	s.logger.Info("compared the flat copy with IAVL", "height", height, "records_by_store", counts, "elapsed", time.Since(started))
	return nil
}

// differs reports whether err says that the copy is wrong, and not only that the
// comparison failed.
func differs(err error) bool {
	var difference *live.Difference
	return errors.As(err, &difference)
}

func (s *Shadow) markDiffers(reason error) (err error) {
	defer func() {
		if err != nil {
			err = s.keepRefusal(err)
		}
	}()
	file, err := os.OpenFile(filepath.Join(s.dataDir, differsFile), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(file, reason)
	if err := errors.Join(err, file.Sync(), file.Close()); err != nil {
		return err
	}
	return syncDir(s.dataDir)
}

// Even an empty refusal marker blocks adoption. Linking the existing ownership
// marker needs no new inode or data block for the diagnostic.
func (s *Shadow) keepRefusal(cause error) error {
	err := os.Link(filepath.Join(s.dataDir, ownedFile), filepath.Join(s.dataDir, differsFile))
	if errors.Is(err, os.ErrNotExist) {
		// After ownership passes, only the used marker remains.
		err = os.Link(filepath.Join(s.dataDir, usedFile), filepath.Join(s.dataDir, differsFile))
	}
	if err == nil || errors.Is(err, os.ErrExist) {
		err = syncDir(s.dataDir)
	}
	if err != nil {
		return fmt.Errorf("%w: %w", errNotMarked, errors.Join(cause, err))
	}
	return fmt.Errorf("could not write the comparison diagnostic: %w", cause)
}

// refuseDiffers refuses the switch after a comparison has found a difference.
func (s *Shadow) refuseDiffers() error {
	path := filepath.Join(s.dataDir, differsFile)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	reason, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if !s.scheduled {
		return fmt.Errorf("this node cannot switch, because a comparison found a wrong flat copy. To run on with IAVL, "+
			"start it without --%s. To switch, keep a copy of %s for the developers, then remove it and %s, and start the "+
			"node again with the same flags: it makes a fresh copy. The difference: %s",
			SwitchFlag, path, s.path(flatName), reason)
	}
	return fmt.Errorf("flat comparison failed (see %s): %s", path, reason)
}
