//go:build !nibiru_flat_staged

package flatshadow

import (
	"context"
	"errors"

	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"

	cmtcfg "github.com/NibiruChain/nibiru/v2/bft/config"
)

// staged is the state of a copy that follows a running node.
type staged struct{}

func (s *Shadow) open(name string) (dbm.DB, error) {
	return cmtcfg.OpenDBWithLogger(name, dbm.PebbleDBBackend, s.dataDir, s.logger)
}

// Only a flag can ask for a switch without a committed plan.
func (*Shadow) switchCopy(context.Context, dbm.DB, stoppedApp, int64) (bool, error) {
	return false, errors.New("no scheduled flat upgrade")
}

// comparedBefore is false, so finish compares the whole copy.
func (*Shadow) comparedBefore(context.Context, dbm.DB, *pebble.DB, int64, int64) (bool, error) {
	return false, nil
}
