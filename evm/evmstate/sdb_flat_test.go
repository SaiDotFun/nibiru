package evmstate_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
	gethcore "github.com/ethereum/go-ethereum/core/types"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
)

// A context that the StateDB hands out has a store layer of its own. After a
// revert to an earlier snapshot, nothing written through that context remains,
// and it can no longer change the state. This holds with and without shared
// layers.
func TestSnapshotsWithHandedOutContext(t *testing.T) {
	slot := func(i byte) common.Hash { return common.Hash{31: i} }
	for _, flat := range []bool{false, true} {
		deps := evmtest.NewTestDeps()
		k := deps.EvmKeeper
		k.SetFlatSnapshots(flat)
		sdb := deps.NewStateDB()
		sdb.CreateContract(taddr)
		sdb.SetState(taddr, slot(1), slot(1))

		sdb.Snapshot()
		before := sdb.Snapshot()
		sdb.SetState(taddr, slot(1), slot(2))
		ctx := sdb.Ctx()
		k.SetState(ctx, taddr, slot(2), slot(2).Bytes())
		require.Equal(t, slot(2), sdb.GetState(taddr, slot(2)), "flat=%t", flat)
		sdb.Snapshot()
		sdb.SetState(taddr, slot(1), slot(3))

		sdb.RevertToSnapshot(before)
		k.SetState(ctx, taddr, slot(3), slot(3).Bytes())
		check := func() {
			require.Equal(t, slot(1), sdb.GetState(taddr, slot(1)), "flat=%t", flat)
			require.Equal(t, common.Hash{}, sdb.GetState(taddr, slot(2)), "flat=%t", flat)
			require.Equal(t, common.Hash{}, sdb.GetState(taddr, slot(3)), "flat=%t", flat)
		}
		check()
		deps.Commit()
		sdb = deps.NewStateDB()
		check()
	}
}

// A retained context keeps reading the state it observed before a rollback,
// and neither rollback nor subsequent live writes alter its view. Committing
// with or without a rollback must match stacked layers.
func TestHandedOutContextReadsAcrossRollback(t *testing.T) {
	slot := func(i byte) common.Hash { return common.Hash{31: i} }
	run := func(flat bool) (out [2]map[string]common.Hash) {
		// Case 1: rollback after handOut, followed by live writes and commit.
		{
			deps := evmtest.NewTestDeps()
			k := deps.EvmKeeper
			k.SetFlatSnapshots(flat)
			sdb := deps.NewStateDB()
			sdb.CreateContract(taddr)
			sdb.SetState(taddr, slot(1), slot(1))
			sdb.SetState(taddr, slot(4), slot(4))

			snap := sdb.Snapshot()
			sdb.SetState(taddr, slot(1), slot(2))
			sdb.SetState(taddr, slot(4), common.Hash{})
			retained := sdb.Ctx()

			sdb.RevertToSnapshot(snap)
			sdb.SetState(taddr, slot(3), slot(3))

			out[0] = map[string]common.Hash{
				"live1":     sdb.GetState(taddr, slot(1)),
				"live3":     sdb.GetState(taddr, slot(3)),
				"live4":     sdb.GetState(taddr, slot(4)),
				"retained1": k.GetState(retained, taddr, slot(1)),
				"retained3": k.GetState(retained, taddr, slot(3)),
				"retained4": k.GetState(retained, taddr, slot(4)),
			}

			deps.Commit()
			sdb = deps.NewStateDB()
			out[0]["committed1"] = sdb.GetState(taddr, slot(1))
			out[0]["committed3"] = sdb.GetState(taddr, slot(3))
			out[0]["committed4"] = sdb.GetState(taddr, slot(4))
		}

		// Case 2: commit through a handed-out context copied from a shared layer,
		// including an overwrite through ctx and a nested reverted snapshot above it.
		{
			deps := evmtest.NewTestDeps()
			k := deps.EvmKeeper
			k.SetFlatSnapshots(flat)
			sdb := deps.NewStateDB()
			sdb.CreateContract(taddr)
			sdb.SetState(taddr, slot(1), slot(1))

			sdb.Snapshot()
			sdb.SetState(taddr, slot(1), slot(2))
			sdb.SetState(taddr, slot(2), slot(2))
			ctx := sdb.Ctx()
			k.SetState(ctx, taddr, slot(1), slot(5).Bytes())
			k.SetState(ctx, taddr, slot(3), slot(3).Bytes())

			afterCtx := sdb.Snapshot()
			sdb.SetState(taddr, slot(1), slot(9))
			sdb.RevertToSnapshot(afterCtx)

			deps.Commit()
			sdb = deps.NewStateDB()
			out[1] = map[string]common.Hash{
				"committed1": sdb.GetState(taddr, slot(1)),
				"committed2": sdb.GetState(taddr, slot(2)),
				"committed3": sdb.GetState(taddr, slot(3)),
			}
		}
		return out
	}

	want := run(false)
	require.Equal(t, slot(1), want[0]["live1"])
	require.Equal(t, slot(2), want[0]["retained1"])
	require.Equal(t, common.Hash{}, want[0]["retained3"])
	require.Equal(t, common.Hash{}, want[0]["retained4"])
	require.Equal(t, slot(5), want[1]["committed1"])

	got := run(true)
	require.Equal(t, want, got)
}

// A revert restores storage, transient storage, the access list and the logs of
// its snapshot, with and without shared layers.
func TestRevertRestoresAllStateOfSnapshot(t *testing.T) {
	hash := func(i int) common.Hash { return common.Hash{31: byte(i)} }
	for _, flat := range []bool{false, true} {
		deps := evmtest.NewTestDeps()
		deps.EvmKeeper.SetFlatSnapshots(flat)
		sdb := deps.NewStateDB()
		sdb.CreateContract(taddr)

		// Each step overwrites slot 0 and adds an entry of its own.
		change := func(step int) {
			for _, slot := range []common.Hash{hash(0), hash(step)} {
				sdb.SetState(taddr, slot, hash(step))
				sdb.SetTransientState(taddr, slot, hash(step))
			}
			sdb.AddSlotToAccessList(taddr, hash(step))
			sdb.AddAddressToAccessList(common.Address{19: byte(step)})
			sdb.AddLog(&gethcore.Log{Address: taddr, Data: []byte{byte(step)}})
		}
		type slotView struct {
			state, transient     common.Hash
			slotWarm, addrListed bool
		}
		type view struct {
			slots [5]slotView
			logs  []gethcore.Log
		}
		read := func() (v view) {
			for i := range v.slots {
				_, warm := sdb.SlotInAccessList(taddr, hash(i))
				v.slots[i] = slotView{
					state:      sdb.GetState(taddr, hash(i)),
					transient:  sdb.GetTransientState(taddr, hash(i)),
					slotWarm:   warm,
					addrListed: sdb.AddressInAccessList(common.Address{19: byte(i)}),
				}
			}
			for _, log := range sdb.Logs() {
				v.logs = append(v.logs, *log)
			}
			return v
		}

		change(1)
		first := read()
		outer := sdb.Snapshot()
		change(2)
		second := read()
		require.NotEqual(t, first, second)
		inner := sdb.Snapshot()

		change(3)
		sdb.RevertToSnapshot(inner)
		require.Equal(t, second, read(), "flat=%t", flat)

		// The same snapshot again, now with a context given to other code.
		change(3)
		sdb.Ctx()
		sdb.Snapshot()
		change(4)
		sdb.RevertToSnapshot(inner)
		require.Equal(t, second, read(), "flat=%t", flat)

		sdb.RevertToSnapshot(outer)
		require.Equal(t, first, read(), "flat=%t", flat)
	}
}
