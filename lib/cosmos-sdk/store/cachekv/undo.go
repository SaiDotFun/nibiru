package cachekv

import (
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/internal/conv"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/cachekv/internal"
)

// UndoLog records writes to one or more stores so they can be taken back. It
// replaces a stack of cache layers, where every read walks through the stack.
//
// Entries cached by reads stay after a revert. In a stack of layers, a read
// fills every layer below it too.
type UndoLog struct {
	entries []undoEntry
	// logged holds the keys with an entry since the last call of Mark. One entry
	// is enough to go back to that point.
	logged map[loggedKey]struct{}
}

type loggedKey struct {
	store *Store
	key   string
}

type undoEntry struct {
	store *Store
	key   string
	prev  *cValue // nil if the key was not cached
}

// SetUndoLog makes the store record its writes in "log". Call it on a new store.
func (store *Store) SetUndoLog(log *UndoLog) { store.undo = log }

// Mark returns the position to pass to RevertTo to come back to this point.
func (log *UndoLog) Mark() int {
	log.logged = nil
	return len(log.entries)
}

// RevertTo takes back every write since Mark returned "n". No iterator of the
// stores may be open.
func (log *UndoLog) RevertTo(n int) {
	log.logged = nil
	if n >= len(log.entries) {
		return
	}
	for i := len(log.entries) - 1; i >= n; i-- {
		log.entries[i].undo()
		log.entries[i] = undoEntry{}
	}
	log.entries = log.entries[:n]
}

// Reset forgets all entries. Call it after the stores are written to their
// parents.
func (log *UndoLog) Reset() { log.entries, log.logged = nil, nil }

// record saves the current entry of "key", once after each Mark. The caller holds the store's lock.
func (log *UndoLog) record(store *Store, key []byte) {
	if log == nil {
		return
	}
	if _, ok := log.logged[loggedKey{store, conv.UnsafeBytesToStr(key)}]; ok {
		return
	}
	entry := undoEntry{
		store: store, key: string(key), prev: store.cache[conv.UnsafeBytesToStr(key)],
	}
	log.entries = append(log.entries, entry)
	if log.logged == nil {
		log.logged = make(map[loggedKey]struct{})
	}
	log.logged[loggedKey{store, entry.key}] = struct{}{}
}

func (e undoEntry) undo() {
	s := e.store
	s.mtx.Lock()
	defer s.mtx.Unlock()

	if e.prev != nil && e.prev.dirty {
		s.cache[e.key] = e.prev
		s.unsortedCache[e.key] = struct{}{} // replaces the sorted entry at the next iteration
		return
	}
	if e.prev != nil {
		s.cache[e.key] = e.prev
	} else {
		delete(s.cache, e.key)
	}
	delete(s.unsortedCache, e.key)
	if s.sortedCache != (internal.BTree{}) {
		s.sortedCache.Delete([]byte(e.key))
	}
}
