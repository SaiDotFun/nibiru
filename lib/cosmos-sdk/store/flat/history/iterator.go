package history

import (
	"bytes"
	"errors"

	"github.com/cockroachdb/pebble"
)

// iterator merges live records with the keys that changed after the height.
// The past state wins when both have a key.
type iterator struct {
	live      *pebble.Iterator
	prefixLen int
	past      *pastIterator // nil at the tip
	reverse   bool

	valid   bool
	usePast bool // the current record comes from past
	useLive bool // live is at the current key
	err     error
}

func (it *iterator) liveKey() []byte { return it.live.Key()[it.prefixLen:] }

// settle picks the next record, skipping keys that were absent at the height.
func (it *iterator) settle() {
	for {
		it.valid = false
		if it.past != nil && it.past.err != nil {
			it.err = it.past.err
			return
		}
		if it.err = it.live.Error(); it.err != nil {
			return
		}
		it.useLive = it.live.Valid()
		it.usePast = it.past != nil && it.past.valid
		if !it.useLive && !it.usePast {
			return
		}
		if it.useLive && it.usePast {
			order := bytes.Compare(it.liveKey(), it.past.key)
			if it.reverse {
				order = -order
			}
			it.useLive, it.usePast = order <= 0, order >= 0
		}
		if !it.usePast || it.past.value.Present {
			it.valid = true
			return
		}
		it.advance()
	}
}

// advance moves every source that is at the current key.
func (it *iterator) advance() {
	if it.useLive {
		if it.reverse {
			it.live.Prev()
		} else {
			it.live.Next()
		}
	}
	if it.usePast {
		it.past.next()
	}
}

func (it *iterator) Valid() bool { return it.valid }

func (it *iterator) Next() {
	it.assertValid()
	it.advance()
	it.settle()
}

func (it *iterator) Key() []byte {
	it.assertValid()
	if it.usePast {
		return it.past.key
	}
	return it.liveKey()
}

func (it *iterator) Value() []byte {
	it.assertValid()
	if it.usePast {
		return it.past.value.Bytes
	}
	return it.live.Value()
}

func (it *iterator) assertValid() {
	if !it.valid {
		panic("flat: iterator is invalid")
	}
}

func (it *iterator) Error() error { return it.err }

func (it *iterator) Close() error {
	it.valid = false
	err := it.live.Close()
	if it.past != nil {
		err = errors.Join(err, it.past.it.Close())
	}
	return err
}
