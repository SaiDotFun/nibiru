//go:build pebbledb && nibiru_upgrade_e2e_next && nibiru_flat_upgrade

package flatshadow

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/flags"
	sdkserver "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/server"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/history"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash/verify"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/live"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/prune"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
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
	// These cases exercise repair while the fallback still exists. The
	// comparison still runs. HistoryRestart covers release separately.
	t.Setenv("NIBIRU_BACKFILL_MODE", "disabled")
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
	if copyBeside != nil {
		copyBeside(n, switchAt-4)
	} else {
		n.blocks(switchAt - 4)
	}
	initial := n.app.LastCommitID()
	require.NoError(t, n.db.Close())
	if copyBeside == nil {
		// An ordinary build leaves a copy only when the switch itself stops.
		n.interruptReplay("holding")
		for _, file := range []string{"flat.db", journalDir, ownedFile} {
			_, err := os.Stat(filepath.Join(n.dir, file))
			require.NoError(t, err)
		}
	}
	type outcome struct {
		ID    types.CommitID
		State []string
	}
	var want []outcome
	for _, test := range []string{"direct", "comparison-repair", "comparison-source", "comparison-child", "missing", "empty", "wrong-name", "malformed", "stale", "skip", "unowned", "differs", "marker-only", "rejected-left", "rejected-again", "changed-after-mark", "broken-copy", "missing-manifest", "missing-table", "short-table", "damaged-active", "damaged-canceled", "missing-active-table", "short-active-table", "checksum-active", "checksum-before", "missing-active-manifest", "past", "history-missing", "history-mismatch", "history-latest", "switch-latest", "missing-current", "empty-current", "missing-active-current", "empty-active-current", "checksum-metadata", "partial-marker", "partial-table"} {
		t.Run(test, func(t *testing.T) {
			home := t.TempDir()
			r := n.in(filepath.Join(home, "data"))
			r.t = t
			require.NoError(t, os.CopyFS(r.dir, os.DirFS(n.dir)))
			require.NoError(t, os.CopyFS(filepath.Join(r.dir, "wasm"), os.DirFS("data/wasm")))
			move := func(name string) {
				require.NoError(t, os.Rename(filepath.Join(r.dir, name), filepath.Join(home, name)))
			}
			partial := test == "partial-marker" || test == "partial-table"
			if test == "direct" || test == "comparison-repair" || test == "comparison-source" || test == "comparison-child" || test == "marker-only" || test == "past" || partial {
				for _, file := range []string{"flat.db", journalDir, ownedFile} {
					move(file)
				}
			}
			write := func(name string, b []byte) { require.NoError(t, os.WriteFile(filepath.Join(r.dir, name), b, 0600)) }
			file := upgradetypes.UpgradeInfoFilename
			write(file, raw)
			damage := func() {
				switch test {
				case "missing-current", "missing-active-current":
					require.NoError(t, os.Remove(filepath.Join(r.dir, "flat.db", "CURRENT")))
					return
				case "empty-current", "empty-active-current":
					require.NoError(t, os.Truncate(filepath.Join(r.dir, "flat.db", "CURRENT"), 0))
					return
				case "missing-table", "short-table", "missing-active-table", "short-active-table", "checksum-active", "checksum-metadata", "checksum-before", "partial-table":
					db, err := openPebble(flatName, r.dir, &pebble.Options{DisableAutomaticCompactions: test == "checksum-metadata"})
					require.NoError(t, err)
					raw := db.(pebbleBacked).DB()
					require.NoError(t, raw.Flush())
					meta := flat.MetaKey("test/only-metadata")
					if test == "checksum-metadata" {
						require.NoError(t, raw.Set(meta, make([]byte, 256), pebble.Sync))
						require.NoError(t, raw.Flush())
					}
					require.NoError(t, db.Close())
					db, err = openPebble(flatName, r.dir, &pebble.Options{ReadOnly: true})
					require.NoError(t, err)
					levels, err := db.(pebbleBacked).DB().SSTables()
					require.NoError(t, err)
					require.NoError(t, db.Close())
					var file string
					for _, level := range levels {
						for _, table := range level {
							if test == "checksum-metadata" && (!slices.Equal(table.Smallest.UserKey, meta) || !slices.Equal(table.Largest.UserKey, meta)) {
								continue
							}
							file = filepath.Join(r.dir, "flat.db", table.BackingSSTNum.String()+".sst")
							break
						}
						if file != "" {
							break
						}
					}
					require.NotEmpty(t, file)
					if test == "checksum-before" || test == "checksum-active" || test == "checksum-metadata" || test == "partial-table" {
						f, err := os.OpenFile(file, os.O_RDWR, 0)
						require.NoError(t, err)
						var b [1]byte
						offset := int64(50)
						if test == "checksum-metadata" {
							offset = 0
						}
						_, err = f.ReadAt(b[:], offset)
						require.NoError(t, err)
						b[0] ^= 1
						_, err = f.WriteAt(b[:], offset)
						require.NoError(t, err)
						require.NoError(t, f.Close())
						_, err = readTable(t.Context(), file, nil)
						require.Error(t, err)
					} else if test == "missing-table" || test == "missing-active-table" {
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
			case "partial-marker", "partial-table":
				r.interruptReplay("import verify")
				if test == "partial-table" {
					damage()
					break
				}
				s := newChooser(r.dir, log.NewNopLogger())
				db, _, err := s.openFlat()
				require.NoError(t, err)
				it, err := dbm.IteratePrefix(db, flat.MetaKey("import/shard/"))
				require.NoError(t, err)
				require.True(t, it.Valid())
				key, marker := slices.Clone(it.Key()), slices.Clone(it.Value())
				require.NoError(t, it.Close())
				require.NoError(t, db.SetSync(key, marker[:len(marker)-1]))
				require.NoError(t, db.Close())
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
			case "broken-copy", "missing-current", "empty-current", "missing-manifest", "missing-table", "short-table", "checksum-before":
				damage()
			case "switch-latest":
				ok, err := r.chooseReplay(t.Context())
				require.NoError(t, err)
				require.True(t, ok)
				old := r.in(r.dir)
				old.openDB()
				require.NoError(t, old.db.SetSync([]byte("s/latest"), []byte{0xff}))
				require.NoError(t, old.db.Close())
			case "past":
				old := r.in(r.dir)
				old.openDB()
				old.app = ordinarySuccessor(old.db)
				old.blocks(2)
				require.NoError(t, old.db.Close())
				move(file)
				t.Run("checked", func(t *testing.T) {
					const chain = "nibiru-localnet-0"
					check := func(int64, []byte, []byte, func() (tmproto.Header, error)) error {
						t.Fatal("cannot reconcile a predecessor past U")
						return nil
					}
					logger := log.NewNopLogger()
					selected, err := ChooseActivation(t.Context(), r.dir, chain, false, nil, func() (dbm.DB, error) { return OpenFrozen(r.dir) }, logger, check)
					require.ErrorContains(t, err, "IAVL has advanced past mandatory block")
					require.False(t, selected)
					u, err := upgrades.FlatUpgrade(chain)
					require.NoError(t, err)
					require.NotNil(t, u)
					dir := filepath.Join(r.dir, "flat.db")
					require.NoError(t, os.Mkdir(dir, 0700))
					err = newChooser(r.dir, logger).recoverUnreadable(t.Context(), true, u, check)
					require.ErrorContains(t, err, "IAVL has advanced past mandatory block")
					require.DirExists(t, dir)
					require.NoError(t, os.Remove(dir))
				})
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
				if test == "switch-latest" || test == "history-latest" || test == "past" {
					last, err := rootmulti.ReadLatestVersion(routed.(withFrozen).frozen)
					require.NoError(t, err)
					require.Equal(t, initial.Version, last)
				}
				option, err := StoreOption(routed, logger)
				require.NoError(t, err)
				r.db = db
				r.app = app.NewNibiruApp(logger, routed, nil, true, opts, option)
				closeStore, err := CloseStore(r.app)
				require.NoError(t, err)
				return func() { require.NoError(t, closeStore()); require.NoError(t, routed.Close()) }
			}
			pv := new(countedSigner)
			sourceDamage := test == "comparison-source" || test == "comparison-child"
			if test == "comparison-repair" || sourceDamage {
				var nodeKey, saved []byte
				func() {
					stop := open()
					defer stop()
					db := r.app.CommitMultiStore().(*historyStore).db
					guard := GuardSigner(db, log.NewNopLogger())(pv)
					if sourceDamage {
						old := db.worker.source
						require.NoError(t, old.reopenWritable(t.Context()))
						root, err := old.Get(binary.BigEndian.AppendUint64([]byte("s/k:bank/r"), uint64(initial.Version)))
						require.NoError(t, err)
						require.NotEmpty(t, root)
						nodeKey = append([]byte("s/k:bank/n"), root...)
						saved, err = old.Get(nodeKey)
						require.NoError(t, err)
						require.NotEmpty(t, saved)
						if test == "comparison-child" {
							// Keep the root readable so startup can authorize the plan.
							parent, err := iavlnode.Decode(saved, root)
							require.NoError(t, err)
							require.NotEmpty(t, parent.Left)
							nodeKey = append([]byte("s/k:bank/n"), parent.Left...)
							saved, err = old.Get(nodeKey)
							require.NoError(t, err)
							require.NotEmpty(t, saved)
						}
						require.NoError(t, old.DeleteSync(nodeKey))
					} else {
						key := flat.LiveKey("bank", []byte("comparison-fixture"))
						require.NoError(t, db.raw.Set(key, []byte("extra"), pebble.Sync))
					}
					r.blocks(1)
					select {
					case failure := <-ComparisonFailure(db):
						if sourceDamage {
							require.ErrorIs(t, failure, live.ErrSourceDamage)
							pending, err := prune.PendingComparison(db.raw)
							require.NoError(t, err)
							require.Equal(t, initial.Version, pending)
						} else {
							require.True(t, differs(failure), "%v", failure)
						}
						require.True(t, CanRepair(failure))
					case <-time.After(30 * time.Second):
						t.Fatal("the comparison did not stop signing")
					}
					require.ErrorIs(t, guard.SignVote("chain", nil), errComparisonFailed)
					require.ErrorIs(t, guard.SignProposal("chain", nil), errComparisonFailed)
					require.Zero(t, pv.calls)
				}()
				if sourceDamage {
					for range 2 {
						selected, err := r.chooseReplay(t.Context())
						if test == "comparison-child" {
							require.ErrorContains(t, err, "failed verification after rebuild")
							require.ErrorContains(t, err, joinAgain)
						} else {
							require.ErrorContains(t, err, "read latest upgrade state")
						}
						require.False(t, selected)
					}
					old := r.in(r.dir)
					old.openDB()
					require.NoError(t, old.db.SetSync(nodeKey, saved))
					require.NoError(t, old.db.Close())
				}
				r = n.in(r.dir)
				r.t = t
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
				if test == "history-missing" || test == "history-mismatch" {
					// These starts exercise optional history after comparison.
					db := r.app.CommitMultiStore().(*historyStore).db
					require.Eventually(t, func() bool {
						ok, err := prune.ComparisonPassed(db.raw, initial.Version, initial.Hash)
						return err == nil && ok
					}, 30*time.Second, 10*time.Millisecond)
				}
			}
			run()
			if test == "comparison-repair" || sourceDamage {
				marked, err := ComparisonMarked(r.dir)
				require.NoError(t, err)
				require.False(t, marked)
			}
			if test == "changed-after-mark" || partial {
				require.DirExists(t, filepath.Join(r.dir, "flat-rejected", "flat.db"))
			}
			write(file, []byte("{"))
			switch test {
			case "damaged-active", "damaged-canceled", "missing-active-current", "empty-active-current", "missing-active-manifest", "missing-active-table", "short-active-table", "checksum-active", "checksum-metadata":
				damage()
				if test == "damaged-canceled" {
					ctx, cancel := context.WithCancel(t.Context())
					cancel()
					_, err := ChooseActivation(ctx, r.dir, "nibiru-localnet-0", false, nil, nil, log.NewNopLogger(), func(int64, []byte, []byte, func() (tmproto.Header, error)) error {
						t.Fatal("replay after cancellation")
						return nil
					})
					require.ErrorIs(t, err, context.Canceled)
				}
				gap := errors.New("missing replay block")
				_, err := ChooseActivation(t.Context(), r.dir, "nibiru-localnet-0", false, nil, nil, log.NewNopLogger(), func(h int64, _, _ []byte, _ func() (tmproto.Header, error)) error {
					require.EqualValues(t, switchAt, h)
					return gap
				})
				require.ErrorIs(t, err, gap)
				require.DirExists(t, filepath.Join(r.dir, "flat.db"))
				require.NoDirExists(t, filepath.Join(r.dir, "flat-rejected-active"))
				if test == "damaged-canceled" {
					checked := false
					selected, err := ChooseActivation(t.Context(), r.dir, "nibiru-localnet-0", false, nil, nil, log.NewNopLogger(), func(h int64, _, _ []byte, _ func() (tmproto.Header, error)) error {
						require.EqualValues(t, switchAt, h)
						checked = true
						return nil
					})
					require.NoError(t, err)
					require.True(t, checked && selected)
				}
				r = n.in(r.dir)
				r.t = t
				run()
				write(file, []byte("{"))
			case "history-latest":
				old := r.in(r.dir)
				old.openDB()
				require.NoError(t, old.db.SetSync([]byte("s/latest"), []byte{0xff}))
				require.NoError(t, old.db.Close())
				for range 2 {
					closeStore := open()
					require.Equal(t, want[1], outcome{r.app.LastCommitID(), r.state()})
					closeStore()
				}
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
			if test == "comparison-repair" || sourceDamage {
				db := r.app.CommitMultiStore().(*historyStore).db
				require.NoError(t, WaitForLiveCheck(t.Context(), db))
				require.Eventually(t, func() bool {
					passed, err := prune.ComparisonPassed(db.raw, initial.Version, initial.Hash)
					return err == nil && passed
				}, 30*time.Second, 10*time.Millisecond)
				guard := GuardSigner(db, log.NewNopLogger())(pv)
				require.NoError(t, guard.SignVote("chain", &tmproto.Vote{Height: switchAt + 2}))
				require.Equal(t, 1, pv.calls)
			}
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
	require.Len(t, info.StoreInfos, 18)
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
		flat, err := ChooseActivation(t.Context(), dir, "nibiru-localnet-0", false, nil, nil, log.NewNopLogger(), nil)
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

func TestLaterFlatStoreUpgrade(t *testing.T) {
	saved := app.Upgrades
	defer func() { app.Upgrades = saved }()
	app.Upgrades = slices.DeleteFunc(slices.Clone(saved), func(u upgrades.Upgrade) bool { return u.UpgradeName == scheduledName })
	n := newNode(t)
	n.blocks(switchAt - 2)
	n.schedule(upgradetypes.Plan{Name: scheduledName, Height: switchAt})
	n.blocks(1)
	require.NoError(t, n.db.Close())
	app.Upgrades = saved
	ok, err := n.chooseReplay(t.Context())
	require.NoError(t, err)
	require.True(t, ok)
	n.runFlat()

	later := upgrades.NewVanillaUpgrade("later-store-change")
	later.StoreUpgrades.Added = []string{"next-store"}
	logger := log.NewNopLogger()
	open := func(extra bool) func() {
		db, err := OpenStore(n.dir, false, logger)
		require.NoError(t, err)
		option, err := StoreOption(db, logger)
		require.NoError(t, err)
		n.app = app.NewNibiruApp(logger, db, nil, true, sims.AppOptionsMap{flags.FlagChainID: "nibiru-localnet-0"}, option, func(base *baseapp.BaseApp) {
			if extra {
				base.MountStores(types.NewKVStoreKey("next-store"))
			}
		})
		closeStore, err := CloseStore(n.app)
		require.NoError(t, err)
		return func() { require.NoError(t, closeStore()); require.NoError(t, db.Close()) }
	}
	closeFirst := open(false)
	n.schedule(upgradetypes.Plan{Name: later.UpgradeName, Height: switchAt + 2})
	n.blocks(1)
	closeFirst()
	app.Upgrades = append(slices.Clone(saved), later)
	closeNext := open(true)
	defer closeNext()
	n.blocks(1)
	ctx := n.app.NewUncachedContext(true, tmproto.Header{Height: n.height, Time: n.time})
	require.EqualValues(t, switchAt+2, n.app.UpgradeKeeper.GetDoneHeight(ctx, later.UpgradeName))
	info, err := n.app.CommitMultiStore().GetCommitInfo(n.height)
	require.NoError(t, err)
	require.True(t, slices.ContainsFunc(info.StoreInfos, func(store types.StoreInfo) bool { return store.Name == "next-store" }))
}
