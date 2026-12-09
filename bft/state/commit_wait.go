package state

import (
	"fmt"

	abci "github.com/NibiruChain/nibiru/v2/bft/abci/types"
)

// MaxCommitWaitMilliseconds matches x/consensus's maximum on-chain setting.
const MaxCommitWaitMilliseconds uint64 = 30_000

// ValidateCommitWait keeps both fresh and restored state inside the supported
// range. A missing wait uses the local config.
func ValidateCommitWait(wait *abci.CommitWait) error {
	if wait != nil && wait.Milliseconds > MaxCommitWaitMilliseconds {
		return fmt.Errorf("next block commit wait %dms exceeds %dms", wait.Milliseconds, MaxCommitWaitMilliseconds)
	}
	return nil
}

func copyCommitWait(wait *abci.CommitWait) *abci.CommitWait {
	if wait == nil {
		return nil
	}
	return &abci.CommitWait{Milliseconds: wait.Milliseconds}
}
