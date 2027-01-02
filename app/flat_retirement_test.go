//go:build pebbledb

package app_test

import (
	"testing"
	"time"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/oldheights"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
)

func TestFirstFlatRetirement(t *testing.T) {
	logger := log.NewNopLogger()
	source := dbm.NewMemDB()
	defer source.Close()
	opts := sims.AppOptionsMap{flags.FlagHome: t.TempDir()}
	old := app.NewNibiruApp(logger, source, nil, false, opts)
	ms := old.CommitMultiStore().(*rootmulti.Store)
	deleted := []string{"authz", "devgas", "feeibc", "feegrant", "08-wasm", "capability", "ibc", "icacontroller", "icahost", "transfer", "crisis", "oracle"}
	for _, name := range deleted {
		ms.MountStoreWithDB(types.NewKVStoreKey(name), types.StoreTypeIAVL, nil)
	}
	require.NoError(t, old.LoadLatestVersion())
	plan := upgradetypes.Plan{Name: "v3.0.0", Height: 3}
	raw, err := plan.Marshal()
	require.NoError(t, err)
	ms.GetStoreByName("upgrade").(types.KVStore).Set(upgradetypes.PlanKey(), raw)
	for _, name := range deleted {
		if name != "feeibc" {
			ms.GetStoreByName(name).(types.KVStore).Set([]byte("key"), []byte(name))
		}
	}
	ms.Commit()
	ms.Commit()
	info, err := ms.GetCommitInfo(2)
	require.NoError(t, err)
	require.Len(t, info.StoreInfos, 28)
	u := upgrades.NewVanillaUpgrade(plan.Name)
	u.FlatStore = &upgrades.FlatActivation{ChainIDs: []string{"switch-test"}}
	u.StoreUpgrades.Deleted = deleted
	for _, store := range info.StoreInfos {
		u.FlatStore.Stores = append(u.FlatStore.Stores, store.Name)
	}
	prev, entries := app.Upgrades, upgrades.AllUpgrades
	defer func() { app.Upgrades, upgrades.AllUpgrades = prev, entries }()
	app.Upgrades = []upgrades.Upgrade{u}
	upgrades.AllUpgrades = app.Upgrades

	// Both offline commands open IAVL without a chain ID.
	require.NoError(t, old.UpgradeKeeper.DumpUpgradeInfoToDisk(3, plan))
	export := app.NewNibiruApp(logger, source, nil, false, opts)
	require.False(t, export.UpgradeKeeper.HasMandatoryUpgrade())
	require.NoError(t, export.LoadHeight(1))
	rollback := app.NewNibiruApp(logger, source, nil, true, opts)
	require.NoError(t, rollback.CommitMultiStore().(*rootmulti.Store).CheckRollback(1))

	db, err := dbm.NewPebbleDB("flat", t.TempDir())
	require.NoError(t, err)
	defer db.Close()
	_, err = live.Import(t.Context(), source, db, live.Options{})
	require.NoError(t, err)
	_, err = multi.Adopt(db.DB(), 2, info.Timestamp)
	require.NoError(t, err)
	opts[flags.FlagChainID] = "switch-test"
	open := func(s *multi.Store) {
		a := app.NewNibiruApp(logger, db, nil, false, opts, func(b *baseapp.BaseApp) { b.SetCMS(s) })
		require.NoError(t, a.LoadLatestVersion())
	}
	bad := multi.NewStore(db.DB(), logger)
	key := flat.LiveKey("feeibc", []byte("unexpected"))
	require.NoError(t, db.Set(key, []byte{1}))
	require.PanicsWithValue(t, "feeibc must be empty before retirement", func() { open(bad) })
	require.NoError(t, bad.Close())
	require.NoError(t, db.Delete(key))
	for attempt := range 2 {
		s := multi.NewStore(db.DB(), logger)
		open(s)
		before, err := s.GetCommitInfo(2)
		require.NoError(t, err)
		require.Len(t, before.StoreInfos, 28)
		found, err := s.HasLiveRecords("authz")
		require.NoError(t, err)
		require.True(t, found)
		if attempt == 1 {
			s.SetCommitHeader(tmproto.Header{Height: 3, Time: time.Unix(3, 0)})
			s.Commit()
			after, err := s.GetCommitInfo(3)
			require.NoError(t, err)
			require.Len(t, after.StoreInfos, 16)
			for _, name := range deleted {
				found, err := s.HasLiveRecords(name)
				require.NoError(t, err)
				require.False(t, found)
				found, err = db.Has(flat.SummaryKey(name))
				require.NoError(t, err)
				require.False(t, found)
			}
		}
		require.NoError(t, s.Close())
	}

	report, err := oldheights.Check(t.Context(), db.DB(), source)
	require.NoError(t, err)
	require.EqualValues(t, 2, report.Verified, "%+v", report)
}
