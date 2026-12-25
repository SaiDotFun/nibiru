package cachemulti

import "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv"

// SetUndoLog makes every store of a new branch record its writes in "log".
func (cms Store) SetUndoLog(log *cachekv.UndoLog) {
	cms.db.(*cachekv.Store).SetUndoLog(log)
	for _, store := range cms.stores {
		store.(*cachekv.Store).SetUndoLog(log)
	}
}
