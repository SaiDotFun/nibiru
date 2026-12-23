//go:build wasmbench && cgo

package wasmbench

/*
#include <stdlib.h>
void wasmbenchDoseRoundTrip(void);
*/
import "C"

import "github.com/NibiruChain/nibiru/v2/lib/wasmvm/wvm"

//export wasmbenchDoseNoop
func wasmbenchDoseNoop() {}

// Dose adds work to Wasm storage callbacks. Use Counts only on an untimed,
// serial sweep. A zero Dose still wraps the store for the K=0 control.
type Dose struct {
	RoundTrips  int
	ValueCopies int
	Counts      *DoseCounts
}

type DoseCounts struct {
	Operations uint64
	Values     uint64
}

func (d Dose) Before(_ Call, cb Callbacks) (Callbacks, func(any, uint64, error)) {
	cb.Store = doseStore{KVStore: cb.Store, dose: d}
	return cb, nil
}

func (d Dose) operation() {
	if d.Counts != nil {
		d.Counts.Operations++
	}
	for range d.RoundTrips {
		C.wasmbenchDoseRoundTrip()
	}
}

func (d Dose) copyValue(value []byte) {
	if len(value) == 0 {
		return
	}
	if d.Counts != nil {
		d.Counts.Values++
	}
	for range d.ValueCopies {
		buf := C.CBytes(value)
		_ = C.GoBytes(buf, C.int(len(value)))
		C.free(buf)
	}
}

type doseStore struct {
	wvm.KVStore
	dose Dose
}

func (s doseStore) Get(key []byte) []byte {
	s.dose.operation()
	value := s.KVStore.Get(key)
	s.dose.copyValue(value)
	return value
}

func (s doseStore) Set(key, value []byte) {
	s.dose.operation()
	s.dose.copyValue(value)
	s.KVStore.Set(key, value)
}

func (s doseStore) Delete(key []byte) {
	s.dose.operation()
	s.KVStore.Delete(key)
}

func (s doseStore) Iterator(start, end []byte) wvm.Iterator {
	s.dose.operation()
	return doseIterator{Iterator: s.KVStore.Iterator(start, end), dose: s.dose}
}

func (s doseStore) ReverseIterator(start, end []byte) wvm.Iterator {
	s.dose.operation()
	return doseIterator{Iterator: s.KVStore.ReverseIterator(start, end), dose: s.dose}
}

type doseIterator struct {
	wvm.Iterator
	dose Dose
}

func (it doseIterator) Valid() bool {
	valid := it.Iterator.Valid()
	if !valid {
		// A terminal db_next callback checks Valid and returns without calling Next.
		it.dose.operation()
	}
	return valid
}

func (it doseIterator) Next() {
	it.dose.operation()
	it.Iterator.Next()
}

func (it doseIterator) Value() []byte {
	value := it.Iterator.Value()
	it.dose.copyValue(value)
	return value
}
