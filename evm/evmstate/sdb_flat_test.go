package evmstate_test

import (
	"testing"

	"github.com/ethereum/go-ethereum/common"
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
