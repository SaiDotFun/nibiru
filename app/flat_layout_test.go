//go:build pebbledb

package app_test

import (
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
)

func TestFlatStartupRejectsRetiredLayout(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		committed  bool
	}{
		{"remounted", "retired store authz is still mounted", false},
		{"unapproved deletion", "cannot drop authz without a scheduled store deletion at height 2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logger := log.NewNopLogger()
			db, err := dbm.NewPebbleDB("flat", t.TempDir())
			require.NoError(t, err)
			defer db.Close()
			ms := multi.NewStore(db.DB(), logger)
			ms.MountStoreWithDB(storetypes.NewKVStoreKey("authz"), storetypes.StoreTypeIAVL, nil)
			if tc.committed {
				require.NoError(t, ms.LoadLatestVersion())
				ms.Commit()
				require.NoError(t, ms.Close())
				ms = multi.NewStore(db.DB(), logger)
			}
			defer ms.Close()
			require.PanicsWithValue(t, tc.want, func() {
				app.NewNibiruApp(logger, db, nil, false, sims.NewAppOptionsWithFlagHome(t.TempDir()), func(base *baseapp.BaseApp) { base.SetCMS(ms) })
			})
		})
	}
}
