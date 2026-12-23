package mapping_test

import (
	"os"
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
	"github.com/syndtr/goleveldb/leveldb/opt"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/iavl"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/x/wasm/xcontract/mapping"
)

// TestMappingOverAppDB maps the six module stores of a stopped node's data
// directory, opened read-only: M16_MAINNET_APPDB=<home>/data. It reports
// records, bytes and time per module, every module's error, then Reconcile.
func TestMappingOverAppDB(t *testing.T) {
	dir := os.Getenv("M16_MAINNET_APPDB")
	if dir == "" {
		t.Skip("set M16_MAINNET_APPDB to a stopped node's data directory")
	}
	// Nodes with an empty app-db-backend keep application.db in goleveldb.
	db, err := dbm.NewGoLevelDBWithOpts("application", dir, &opt.Options{ReadOnly: true, ErrorIfMissing: true})
	require.NoError(t, err)
	defer db.Close()

	open := func(name string) storetypes.KVStore {
		s, err := iavl.LoadStore(dbm.NewPrefixDB(db, []byte("s/k:"+name+"/")), nil,
			storetypes.NewKVStoreKey(name), storetypes.CommitID{}, true, 100_000, true)
		require.NoError(t, err, name)
		t.Logf("%s: version %d", name, s.LastCommitID().Version)
		return s
	}
	s := mapping.Stores{
		Bank: open("bank"), Staking: open("staking"), Slashing: open("slashing"),
		Distribution: open("distribution"), Gov: open("gov"), TokenFactory: open("tokenfactory"),
		EVM: open("evm"),
	}

	// x/evidence is not mapped; x-slashing starts with no evidence records.
	ev := open("evidence")
	it := ev.Iterator(nil, nil)
	nEvidence := 0
	for ; it.Valid(); it.Next() {
		nEvidence++
	}
	it.Close()
	t.Logf("evidence: %d records left in x/evidence", nEvidence)

	var r mapping.Report
	failed := false
	run := func(name string, f func(mapping.Sink) error) {
		count, size := 0, 0
		start := time.Now()
		err := f(func(k, v []byte) error { count++; size += len(k) + len(v); return nil })
		t.Logf("%-12s %8d records %10d bytes %v err=%v", name, count, size, time.Since(start), err)
		failed = failed || err != nil
	}
	run("bank", func(out mapping.Sink) (err error) { r.Bank, err = mapping.MapBank(s.Bank, nil, out); return })
	run("staking", func(out mapping.Sink) (err error) { r.Staking, err = mapping.MapStaking(s.Staking, out); return })
	run("slashing", func(out mapping.Sink) (err error) { r.Slashing, err = mapping.MapSlashing(s.Slashing, out); return })
	bond := r.Staking.BondDenom
	if bond == "" {
		bond = "unibi"
	}
	run("distribution", func(out mapping.Sink) (err error) {
		r.Distribution, err = mapping.MapDistribution(s.Distribution, bond, out)
		return
	})
	run("gov", func(out mapping.Sink) (err error) { r.Gov, err = mapping.MapGov(s.Gov, out); return })
	run("tokenfactory", func(out mapping.Sink) (err error) {
		r.TokenFactory, err = mapping.MapTokenFactory(s.TokenFactory, s.Bank, out)
		return
	})
	t.Logf("staking: bonded %s, not bonded %s, %d validators, %d delegations, stale unbonding index %d, queue %d",
		r.Staking.Bonded, r.Staking.NotBonded, r.Staking.Validators, r.Staking.Delegations, r.Staking.StaleUnbondingIndex, r.Staking.StaleUnbondingQueue)
	t.Logf("bank: net_wei %s, %d denoms", r.Bank.NetWei, len(r.Bank.Supply))
	t.Logf("distribution expected %s; gov deposits %s", r.Distribution.Expected, r.Gov.Deposits)
	// Reconcile reads only bank balances, so it runs even if a mapper failed.
	surplus, err := mapping.Reconcile(s.Bank, r)
	t.Logf("reconcile err=%v surplus=%v", err, surplus)
	evmNetWei, err2 := mapping.EVMNetWei(s.EVM)
	t.Logf("EVM NetWeiBlockDelta %s err=%v", evmNetWei, err2)
	require.False(t, failed || err != nil || err2 != nil, "see above")
	require.True(t, r.Bank.NetWei.Equal(evmNetWei), "bank net_wei %s", r.Bank.NetWei)
}
