package evmstate_test

import (
	"math/rand"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
)

// The access list must match a model that copies the whole list at each
// snapshot, under random additions, snapshots and reverts.
func TestAccessListMatchesCopies(t *testing.T) {
	type access struct {
		addr common.Address
		slot common.Hash // zero for the address itself
	}
	addr := func(i int) common.Address { return common.Address{0: 0xaa, 19: byte(i)} }
	deps := evmtest.NewTestDeps()
	for seed := range int64(200) {
		r := rand.New(rand.NewSource(seed))
		sdb := deps.EvmKeeper.NewSDB(deps.Ctx(), deps.EvmKeeper.TxConfig(deps.Ctx(), common.Hash{}))
		model := map[access]bool{}
		saved := map[int]map[access]bool{}
		var ids []int
		for range 200 {
			a, slot := addr(r.Intn(4)), slotOf(1+r.Intn(4))
			switch op := r.Intn(10); {
			case op < 2:
				sdb.AddAddressToAccessList(a)
				model[access{addr: a}] = true
			case op < 6:
				sdb.AddSlotToAccessList(a, slot)
				model[access{addr: a}], model[access{a, slot}] = true, true
			case op < 8:
				id := sdb.Snapshot()
				ids, saved[id] = append(ids, id), copyOf(model)
			case len(ids) > 0:
				n := r.Intn(len(ids))
				sdb.RevertToSnapshot(ids[n])
				// A revert takes the snapshot again under the same id.
				model = copyOf(saved[ids[n]])
				ids = ids[:n+1]
			}
			for i := range 4 {
				require.Equal(t, model[access{addr: addr(i)}], sdb.AddressInAccessList(addr(i)), "seed %d", seed)
				for j := 1; j <= 4; j++ {
					hasAddr, hasSlot := sdb.SlotInAccessList(addr(i), slotOf(j))
					require.Equal(t, model[access{addr: addr(i)}], hasAddr, "seed %d", seed)
					require.Equal(t, model[access{addr(i), slotOf(j)}], hasSlot, "seed %d", seed)
				}
			}
		}
	}
}

func slotOf(i int) common.Hash { return common.Hash{31: byte(i)} }

func copyOf[K comparable](m map[K]bool) map[K]bool {
	out := make(map[K]bool, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}
