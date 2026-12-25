//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/testutil/sims"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	"github.com/NibiruChain/nibiru/v2/x/upgrade"
	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"
)

func TestMandatoryReplay(t *testing.T) {
	successor := app.Upgrades
	defer func() { app.Upgrades = successor }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(successor), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	app.Upgrades = successor
	n.blocks(2)
	plan := upgradetypes.Plan{Name: scheduledName, Height: switchAt, Info: "committed"}
	raw, err := json.Marshal(plan)
	require.NoError(t, err)
	n.schedule(plan)
	n.blocks(1)
	shadow := n.start()
	n.blocks(1)
	n.waitFor(shadow)
	n.blocks(switchAt - 5)
	n.stopCaughtUp(shadow)
	initial := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	type outcome struct {
		ID    types.CommitID
		State []string
	}
	var want []outcome
	for _, test := range []string{"direct", "missing", "empty", "wrong-name", "malformed", "stale", "skip", "unowned", "differs", "marker-only", "rejected-left", "rejected-again", "changed-after-mark", "broken-copy", "missing-manifest", "missing-table", "short-table", "damaged-active", "missing-active-table", "short-active-table", "missing-active-manifest", "past", "history-missing", "history-mismatch"} {
		t.Run(test, func(t *testing.T) {
			home := t.TempDir()
			r := n.in(filepath.Join(home, "data"))
			r.t = t
			require.NoError(t, os.CopyFS(r.dir, os.DirFS(n.dir)))
			require.NoError(t, os.CopyFS(filepath.Join(r.dir, "wasm"), os.DirFS("data/wasm")))
			move := func(name string) {
				require.NoError(t, os.Rename(filepath.Join(r.dir, name), filepath.Join(home, name)))
			}
			if test == "direct" || test == "marker-only" || test == "past" {
				for _, file := range []string{"flat.db", journalDir, ownedFile} {
					move(file)
				}
			}
			write := func(name string, b []byte) { require.NoError(t, os.WriteFile(filepath.Join(r.dir, name), b, 0600)) }
			file := upgradetypes.UpgradeInfoFilename
			write(file, raw)
			damage := func() {
				switch test {
				case "missing-table", "short-table", "missing-active-table", "short-active-table":
					shadow := &Shadow{dataDir: r.dir, logger: log.NewNopLogger()}
					db, raw, err := shadow.openFlat()
					require.NoError(t, err)
					require.NoError(t, raw.Flush())
					require.NoError(t, db.Close())
					db, err = openPebble(flatName, r.dir, &pebble.Options{ReadOnly: true})
					require.NoError(t, err)
					levels, err := db.(pebbleBacked).DB().SSTables()
					require.NoError(t, err)
					require.NoError(t, db.Close())
					var file string
					for _, level := range levels {
						if len(level) > 0 {
							file = filepath.Join(r.dir, "flat.db", level[0].BackingSSTNum.String()+".sst")
							break
						}
					}
					require.NotEmpty(t, file)
					if test == "missing-table" || test == "missing-active-table" {
						require.NoError(t, os.Remove(file))
					} else {
						require.NoError(t, os.Truncate(file, 1))
					}
					return
				}
				files, err := filepath.Glob(filepath.Join(r.dir, "flat.db", "MANIFEST-*"))
				require.NoError(t, err)
				require.NotEmpty(t, files)
				for _, f := range files {
					if test == "missing-manifest" || test == "missing-active-manifest" {
						require.NoError(t, os.Remove(f))
						continue
					}
					require.NoError(t, os.WriteFile(f, []byte("broken"), 0600))
				}
			}
			opts := sims.AppOptionsMap{flags.FlagHome: home, flags.FlagChainID: "nibiru-localnet-0"}
			switch test {
			case "missing":
				move(file)
			case "empty":
				write(file, nil)
			case "wrong-name":
				write(file, []byte(`{"name":"other","height":8}`))
			case "malformed":
				write(file, []byte("{"))
			case "stale":
				write(file, []byte(`{"name":"e2e-x-upgrade-next","height":99}`))
			case "skip":
				opts[sdkserver.FlagUnsafeSkipUpgrades] = []int{switchAt}
			case "unowned":
				move(ownedFile)
			case "marker-only", "differs":
				write(differsFile, []byte("mismatch"))
			case "rejected-left", "rejected-again":
				saved := filepath.Join(r.dir, "flat-rejected")
				require.NoError(t, os.Mkdir(saved, 0700))
				if test == "rejected-again" {
					require.NoError(t, os.Mkdir(filepath.Join(saved, "flat.db"), 0700))
				}
				write(differsFile, []byte("mismatch"))
			case "changed-after-mark":
				s := &Shadow{dataDir: r.dir, logger: log.NewNopLogger()}
				db, raw, err := s.openFlat()
				require.NoError(t, err)
				mark, err := verify.Check(t.Context(), raw, 1)
				require.NoError(t, err)
				require.NoError(t, mark.Save(raw))
				it, err := raw.NewIter(&pebble.IterOptions{LowerBound: []byte{flat.NSLive}, UpperBound: []byte{flat.NSLive + 1}})
				require.NoError(t, err)
				require.True(t, it.First())
				key := slices.Clone(it.Key())
				value := append(slices.Clone(it.Value()), 1)
				require.NoError(t, it.Close())
				require.NoError(t, raw.Set(key, value, pebble.Sync))
				require.NoError(t, db.Close())
			case "broken-copy", "missing-manifest", "missing-table", "short-table":
				damage()
			case "past":
				old := r.in(r.dir)
				old.openDB()
				old.app = ordinarySuccessor(old.db)
				old.blocks(2)
				require.NoError(t, old.db.Close())
				move(file)
			}
			open := func() func() {
				ok, err := r.chooseReplay(t.Context())
				require.NoError(t, err)
				require.True(t, ok)
				logger := log.NewNopLogger()
				db, err := OpenStore(r.dir, false, logger)
				require.NoError(t, err)
				routed, err := WithRetainedHistory(db, r.dir)
				require.NoError(t, err)
				option, err := StoreOption(routed, logger)
				require.NoError(t, err)
				r.db = db
				r.app = app.NewNibiruApp(logger, routed, nil, true, opts, option)
				closeStore, err := CloseStore(r.app)
				require.NoError(t, err)
				return func() { require.NoError(t, closeStore()); require.NoError(t, routed.Close()) }
			}
			run := func() {
				closeStore := open()
				defer closeStore()
				require.Equal(t, initial, r.app.LastCommitID())
				restored, err := os.ReadFile(filepath.Join(r.dir, file))
				require.NoError(t, err)
				require.JSONEq(t, string(raw), string(restored))
				for i := range 2 {
					r.blocks(1)
					r.checkMandatory()
					got := outcome{r.app.LastCommitID(), r.state()}
					if test == "direct" {
						want = append(want, got)
					} else {
						require.Equal(t, want[i], got)
					}
				}
			}
			run()
			if test == "changed-after-mark" {
				require.DirExists(t, filepath.Join(r.dir, "flat-rejected", "flat.db"))
			}
			write(file, []byte("{"))
			switch test {
			case "damaged-active", "missing-active-manifest", "missing-active-table", "short-active-table":
				damage()
				gap := errors.New("missing replay block")
				_, err := ChooseActivation(t.Context(), r.dir, "nibiru-localnet-0", false, nil, log.NewNopLogger(), func(h int64, _, _ []byte) error {
					require.EqualValues(t, switchAt, h)
					return gap
				})
				require.ErrorIs(t, err, gap)
				require.DirExists(t, filepath.Join(r.dir, "flat.db"))
				require.NoDirExists(t, filepath.Join(r.dir, "flat-rejected-active"))
				r = n.in(r.dir)
				r.t = t
				run()
				write(file, []byte("{"))
			case "history-missing":
				move("application.db")
			case "history-mismatch":
				old := r.in(r.dir)
				old.openDB()
				old.app = ordinarySuccessor(old.db)
				old.height = n.height
				old.blocks(1)
				require.NoError(t, old.db.Close())
			}
			closeStore := open()
			defer closeStore()
			r.checkMandatory()
			require.Equal(t, want[1], outcome{r.app.LastCommitID(), r.state()})
		})
	}
}

func (n *node) checkMandatory() {
	t := n.t
	t.Helper()
	id := n.app.LastCommitID()
	ctx := n.app.NewUncachedContext(true, tmproto.Header{Height: id.Version, Time: n.time})
	require.EqualValues(t, switchAt, n.app.UpgradeKeeper.GetDoneHeight(ctx, scheduledName))
	_, pending := n.app.UpgradeKeeper.GetUpgradePlan(ctx)
	require.False(t, pending)
	reader, err := history.NewReader(n.db.(pebbleBacked).DB(), id.Version)
	require.NoError(t, err)
	defer reader.Close()
	info := types.CommitInfo{Version: id.Version}
	for _, key := range n.app.GetStoreKeys() {
		if _, ok := key.(*types.KVStoreKey); !ok {
			continue
		}
		sum, err := lthash.Scan(reader, key.Name())
		require.NoError(t, err)
		hash := sum.Checksum()
		info.StoreInfos = append(info.StoreInfos, types.StoreInfo{Name: key.Name(), CommitId: types.CommitID{Version: id.Version, Hash: hash[:]}})
	}
	require.Len(t, info.StoreInfos, 24)
	require.Equal(t, id.Hash, info.Hash())
}

func TestMandatorySkipOnIAVL(t *testing.T) {
	n := newNode(t)
	defer func() { require.NoError(t, n.db.Close()) }()
	n.blocks(2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(switchAt - 3)
	require.NoError(t, n.db.Close())
	n.openDB()
	home := t.TempDir()
	require.NoError(t, os.CopyFS(filepath.Join(home, "data", "wasm"), os.DirFS("data/wasm")))
	opts := sims.AppOptionsMap{flags.FlagHome: home, flags.FlagChainID: "nibiru-localnet-0", sdkserver.FlagUnsafeSkipUpgrades: []int{switchAt}}
	n.app = app.NewNibiruApp(log.NewNopLogger(), n.db, nil, true, opts)
	k := n.app.UpgradeKeeper
	require.True(t, k.IsMandatoryUpgrade(scheduledName))
	require.True(t, k.IsSkipHeight(switchAt))
	require.False(t, k.HasHandler(scheduledName))
	cache := n.app.CommitMultiStore().CacheMultiStore()
	ctx := sdk.NewContext(cache, tmproto.Header{Height: switchAt, Time: n.time}, false, log.NewNopLogger())
	plan, found := k.GetUpgradePlan(ctx)
	require.True(t, found)
	require.PanicsWithValue(t, upgrade.BuildUpgradeNeededMsg(plan), func() { upgrade.BeginBlocker(k, ctx, sdk.RequestBeginBlock{}) })
	_, found = k.GetUpgradePlan(ctx)
	require.True(t, found)
}

func TestRepeatedRejectedCopies(t *testing.T) {
	for _, active := range []bool{false, true} {
		s := &Shadow{dataDir: t.TempDir(), logger: log.NewNopLogger()}
		require.NoError(t, os.Mkdir(filepath.Join(s.dataDir, "flat-rejected"), 0700))
		if active {
			require.NoError(t, os.WriteFile(filepath.Join(s.dataDir, usedFile), nil, 0600))
			require.NoError(t, os.Mkdir(s.path(damagedName), 0700))
		}
		for range 3 {
			require.NoError(t, s.claim())
			db, _, err := s.openFlat()
			require.NoError(t, err)
			require.NoError(t, db.Close())
			require.NoError(t, s.preserveCopy(false))
			require.NoDirExists(t, s.path(flatName))
			kept, err := filepath.Glob(filepath.Join(s.dataDir, "flat-rejected*", "flat.db"))
			require.NoError(t, err)
			require.Len(t, kept, 1)
			if active {
				require.DirExists(t, s.path(damagedName))
			}
		}
	}
}

func TestMandatoryDiskErrors(t *testing.T) {
	dir := t.TempDir()
	require.NoError(t, os.Mkdir(filepath.Join(dir, "application.db"), 0700))
	path := filepath.Join(dir, "flat.db")
	require.NoError(t, os.Mkdir(path, 0700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, usedFile), nil, 0600))
	check := func(want error) {
		t.Helper()
		flat, err := ChooseActivation(t.Context(), dir, "nibiru-localnet-0", false, nil, log.NewNopLogger(), nil)
		require.False(t, flat)
		require.ErrorIs(t, err, want)
		require.NotContains(t, err.Error(), "recovery source")
		require.DirExists(t, path)
		require.NoDirExists(t, filepath.Join(dir, damagedName+".db"))
	}
	check(pebble.ErrDBDoesNotExist)
	require.NoError(t, os.WriteFile(filepath.Join(path, "CURRENT"), []byte("MANIFEST-000001\n"), 0600))
	original := openPebble
	t.Cleanup(func() { openPebble = original })
	openPebble = func(name, dir string, opts *pebble.Options) (dbm.DB, error) {
		return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
	}
	check(os.ErrPermission)
}
