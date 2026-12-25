//go:build pebbledb && nibiru_flat_staged

package flatshadow

import (
	"errors"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/vfs"
	"github.com/cockroachdb/pebble/vfs/errorfs"
	"github.com/stretchr/testify/require"
)

// failWrites makes every write to files of the named database fail once armed.
// Databases that are already open, such as application.db, are not affected.
func failWrites(t *testing.T, database string, cause error) (armed *atomic.Bool) {
	armed = new(atomic.Bool)
	real := vfs.Default
	t.Cleanup(func() { vfs.Default = real })
	part := string(filepath.Separator) + database
	vfs.Default = errorfs.Wrap(real, errorfs.InjectorFunc(func(op errorfs.Op, path string) error {
		if armed.Load() && strings.Contains(path, part) {
			switch op {
			case errorfs.OpCreate, errorfs.OpFileWrite, errorfs.OpFileSync, errorfs.OpFilePreallocate:
				return cause
			}
		}
		return nil
	}))
	return armed
}

// Pebble ends the process by default when a commit fails.
func TestAFailedWriteDoesNotStopTheNode(t *testing.T) {
	setTime(t, &stopLimit, time.Second)
	for _, database := range []string{journalDir, flatName + ".db"} {
		for name, cause := range map[string]error{"full disk": syscall.ENOSPC, "I/O error": errors.New("planted")} {
			t.Run(database+" "+name, func(t *testing.T) {
				armed := failWrites(t, database, cause)
				n := newNode(t)
				n.blocks(2)
				s := n.start()
				n.blocks(1)
				require.Eventually(t, func() bool { return s.Height() == n.height }, time.Minute, time.Millisecond)
				armed.Store(true)
				n.blocks(3)
				require.EqualValues(t, 6, n.app.LastBlockHeight())
				_ = s.Stop()
				n.blocks(1)
				n.requireStateSurvives()
			})
		}
	}
}
