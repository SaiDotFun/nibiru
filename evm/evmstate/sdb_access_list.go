package evmstate

// Copyright 2020 The go-ethereum Authors
// This file is part of the go-ethereum library.
//
// The go-ethereum library is free software: you can redistribute it and/or modify
// it under the terms of the GNU Lesser General Public License as published by
// the Free Software Foundation, either version 3 of the License, or
// (at your option) any later version.
//
// The go-ethereum library is distributed in the hope that it will be useful,
// but WITHOUT ANY WARRANTY; without even the implied warranty of
// MERCHANTABILITY or FITNESS FOR A PARTICULAR PURPOSE. See the
// GNU Lesser General Public License for more details.
//
// You should have received a copy of the GNU Lesser General Public License
// along with the go-ethereum library. If not, see <http://www.gnu.org/licenses/>.

import (
	gethcommon "github.com/ethereum/go-ethereum/common"

	"github.com/NibiruChain/nibiru/v2/x/nutil/set"
)

// accessList is an EIP-2930 access list. The specification requires unique slots
// per address, fast membership testing with O(1) lookups, and order
// independence.
//
// Invariant:
//   - addr ∉ map               => not present in accessList
//   - map[addr] -> nil | empty => address present, zero slots
//   - map[addr] -> slots       => address + N slots
type accessList map[gethcommon.Address]set.Set[gethcommon.Hash]

// accessState is the access list of a transaction, and a log of what was added
// to it so that a revert can take it back.
type accessState struct {
	list accessList
	log  []accessEntry
	// marks holds the length of the log at each snapshot.
	marks []int
}

type accessEntry struct {
	addr      gethcommon.Address
	slot      gethcommon.Hash
	addrAdded bool
	slotAdded bool
}

func (a *accessState) add(e accessEntry) {
	if e.addrAdded || e.slotAdded {
		a.log = append(a.log, e)
	}
}

func (a *accessState) snapshot() { a.marks = append(a.marks, len(a.log)) }

func (a *accessState) revert(revid int) {
	n := a.marks[revid]
	a.marks = a.marks[:revid]
	for i := len(a.log) - 1; i >= n; i-- {
		if e := a.log[i]; e.addrAdded {
			delete(a.list, e.addr)
		} else {
			a.list[e.addr].Remove(e.slot)
		}
	}
	a.log = a.log[:n]
}

// AddAddressToAccessList adds the given address to the access list. This
// operation is safe to perform even if the ccess list fork is not active yet.
// This function implements the [vm.StateDB] interface.
func (s *SDB) AddAddressToAccessList(addr gethcommon.Address) {
	added := s.access.list.AddAddress(addr)
	s.access.add(accessEntry{addr: addr, addrAdded: added})
}

// AddSlotToAccessList adds the given (address, slot)-tuple to the access list.
// This operation is safe to perform even if the ccess list fork is not active
// yet.
// This function implements the [vm.StateDB] interface.
func (s *SDB) AddSlotToAccessList(addr gethcommon.Address, slot gethcommon.Hash) {
	addrAdded, slotAdded := s.access.list.AddSlot(addr, slot)
	s.access.add(accessEntry{addr: addr, slot: slot, addrAdded: addrAdded, slotAdded: slotAdded})
}

// AddressInAccessList returns true if the given address is in the access list.
func (s *SDB) AddressInAccessList(addr gethcommon.Address) bool {
	_, ok := s.access.list[addr]
	return ok
}

// SlotInAccessList returns true if the given (address, slot)-tuple is in the
// access list. Checks if a slot for some account is present in the access list,
// returning separate flags for the presence of the account and the slot
// respectively.
func (s *SDB) SlotInAccessList(
	addr gethcommon.Address, slot gethcommon.Hash,
) (addrPresent bool, slotPresent bool) {
	slots, addrPresent := s.access.list[addr]
	return addrPresent, slots.Has(slot)
}

// AddAddress adds an address to the access list, and returns 'true' if the operation
// caused a change (addr was not previously in the list).
func (al accessList) AddAddress(addr gethcommon.Address) bool {
	if _, present := al[addr]; present {
		return false
	}
	al[addr] = make(set.Set[gethcommon.Hash])
	return true
}

// AddSlot adds the specified (addr, slot) combo to the access list.
// Return values are:
// - address added
// - slot added
// For any 'true' value returned, a corresponding journal entry must be made.
func (al accessList) AddSlot(
	addr gethcommon.Address, slot gethcommon.Hash,
) (addrChange bool, slotChange bool) {
	slotset, addrPresent := al[addr]
	if !addrPresent || slotset.Len() == 0 {
		// Address not present, or addr present but no slots there
		addrChange = !addrPresent
		slotChange = true
		slotSet := set.New(slot)
		al[addr] = slotSet
		return addrChange, slotChange
	}
	// There is already an (address,slot) mapping
	if !slotset.Has(slot) {
		slotset.Add(slot) // Add slot change
		return false, true
	}
	// No changes required
	return false, false
}
