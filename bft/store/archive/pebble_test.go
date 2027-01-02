//go:build cgo && pebbledb

package archive

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
)

func TestPebbleReadBoundary(t *testing.T) {
	dir := t.TempDir()
	db, err := dbm.NewPebbleDB("blockstore", dir)
	require.NoError(t, err)
	fillBlocks(t, db, 35)
	require.NoError(t, db.Close())
	db, err = dbm.NewPebbleDB("blockstore", dir)
	require.NoError(t, err)
	defer db.Close()
	checkBoundary(t, db)
}
