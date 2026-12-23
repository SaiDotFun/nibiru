//go:build pebbledb

package flatshadow

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// waitForStatus reads the status as an operator does, while the node runs.
func (n *node) waitForStatus(ready bool, missing string) {
	n.t.Helper()
	require.EventuallyWithT(n.t, func(c *assert.CollectT) {
		status, err := ReadStatus(n.dir)
		if assert.NoError(c, err) {
			assert.Equal(c, ready, status.Ready, status.Missing)
			assert.EqualValues(c, switchAt, status.SwitchHeight)
			assert.Contains(c, status.Missing, missing)
		}
	}, time.Minute, 10*time.Millisecond)
}

func TestStatus(t *testing.T) {
	setTime(t, &statusEvery, 10*time.Millisecond)
	reached, release := holdAt(t, "comparing")
	defer release()
	n := newNode(t)
	_, err := ReadStatus(n.dir)
	require.ErrorContains(t, err, "has run here")
	n.blocks(2)
	s := n.start()
	n.waitForStatus(false, "still being imported") // it starts with the next block
	n.blocks(1)
	<-reached
	n.waitForStatus(false, "has not been compared with IAVL yet")
	release()
	n.waitForStatus(true, "")
	n.blocks(2)
	n.stopCaughtUp(s)

	// A finished comparison counts after a restart.
	n.restart()
	s = n.start()
	n.waitForStatus(true, "")

	n.missWrite()
	n.blocks(1)
	n.waitForStatus(false, `store "upgrade"`)
	require.NoError(t, s.Stop())

	old := Status{Time: time.Now().Add(-2 * statusStale), Ready: true}
	require.NoError(t, s.writeStatus(old))
	_, err = ReadStatus(n.dir)
	require.ErrorContains(t, err, "is stopped")
	require.NoFileExists(t, filepath.Join(n.dir, statusFile+".tmp"))
	require.NoError(t, os.WriteFile(filepath.Join(n.dir, statusFile), []byte("{"), 0o600))
	_, err = ReadStatus(n.dir)
	require.Error(t, err)
}

func TestStatusAfterTheSwitch(t *testing.T) {
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	n.stopCaughtUp(s)
	require.NoError(t, n.db.Close())
	n.requireSwitch()
	_, err := ReadStatus(n.dir)
	require.ErrorContains(t, err, "has switched")
}

func TestStatusOfACopyThatWasGivenUp(t *testing.T) {
	setTime(t, &statusEvery, 10*time.Millisecond)
	n := newNode(t)
	n.blocks(2)
	s := n.start()
	n.blocks(1)
	n.waitForStatus(true, "")
	s.guard.fail(os.ErrDeadlineExceeded)
	n.waitForStatus(false, "restart the node to import it again")
	n.blocks(1) // the node goes on
	require.NoError(t, s.Stop())
}
