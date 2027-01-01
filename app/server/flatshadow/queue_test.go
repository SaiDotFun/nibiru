//go:build pebbledb && nibiru_flat_staged

package flatshadow

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A node that reaches the switch with blocks in the queue is not ready. A stop
// writes them, and the switch needs no import. After a kill they are missing, so
// the switch imports the stopped application. Both have the state of IAVL.
func TestSwitchWithQueuedBlocks(t *testing.T) {
	for _, killed := range []bool{false, true} {
		t.Run(fmt.Sprintf("killed=%t", killed), func(t *testing.T) {
			n := newNode(t)
			n.blocks(2)
			s := n.start()
			n.blocks(1)
			require.Eventually(t, func() bool { return s.status().Ready }, time.Minute, time.Millisecond)
			require.Empty(t, s.Note())
			release, _ := hold(t, s)
			n.blocks(2)
			require.False(t, s.status().Ready)
			require.Contains(t, s.Note(), "still wait for the journal")

			left := n
			if killed {
				left = n.copyTo(t) // the files as a kill leaves them
				release()
			} else {
				time.AfterFunc(200*time.Millisecond, release)
			}
			require.NoError(t, s.Stop())
			require.NoError(t, n.db.Close())

			imports, want := 0, 0
			if killed {
				want = 1
			}
			atStep = func(step string) {
				if step == "imported" {
					imports++
				}
			}
			t.Cleanup(func() { atStep = func(string) {} })
			left.requireSwitch()
			require.Equal(t, want, imports)
		})
	}
}
