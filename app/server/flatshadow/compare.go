package flatshadow

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
)

// CompareFlag compares the whole copy with IAVL again while the node is stopped
// for the switch.
const CompareFlag = "flat-switch-compare"

// differsFile exists once a comparison has found a wrong copy, and says what is
// wrong. It is not part of the copy, so a new import does not remove it: the
// cause can still be there. It refuses only the switch.
const differsFile = "flat-copy.differs"

var errNotMarked = errors.New("cannot record that the flat copy is wrong")

// compareLive compares the copy with a checkpoint of the running node's
// application.db.
func (s *Shadow) compareLive(ctx context.Context, raw *pebble.DB, store *multi.Store) (err error) {
	atStep("comparing")
	dir := s.path(compareName)
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, os.RemoveAll(dir)) }()
	if err := s.source.Checkpoint(dir, pebble.WithFlushedWAL()); err != nil {
		return err
	}
	source, err := s.open(compareName)
	if err != nil {
		return err
	}
	defer func() { err = errors.Join(err, source.Close()) }()
	height := rootmulti.GetLatestVersion(source)
	for store.LastCommitID().Version < height {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
	return s.compare(ctx, source, raw, height, 1)
}

// compare compares every record at height and marks a copy that differs.
func (s *Shadow) compare(ctx context.Context, source dbm.DB, raw *pebble.DB, height int64, workers int) error {
	begin := time.Now()
	records, err := live.Compare(ctx, source, raw, height, live.CompareOptions{Workers: workers})
	if differs(err) {
		return errors.Join(err, s.markDiffers(err))
	} else if err != nil {
		return err
	}
	s.logger.Info("compared the flat copy with IAVL", "height", height, "records", records,
		"elapsed", time.Since(begin).String())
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
			err = fmt.Errorf("%w: %w", errNotMarked, err)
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

// refuseDiffers refuses the switch after a comparison has found a difference.
func (s *Shadow) refuseDiffers() error {
	path := filepath.Join(s.dataDir, differsFile)
	reason, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return err
	}
	return fmt.Errorf("this node cannot switch, because a comparison found a wrong flat copy. Start it without --%s "+
		"to stay on IAVL, and remove %s only when the cause is known: %s", SwitchFlag, path, reason)
}
