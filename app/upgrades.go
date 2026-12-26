package app

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"slices"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/snapshot"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
	authtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/auth/types"
	banktypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/bank/types"
	crisistypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/crisis/types"
	distrtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/distribution/types"
	govtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types"
	govv1types "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/gov/types/v1"
	slashingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/slashing/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"

	"github.com/NibiruChain/nibiru/v2/app/upgrades"
)

var Upgrades = upgrades.AllUpgrades

func (app *NibiruApp) setupUpgrades(chainID string) {
	// see https://github.com/cosmos/cosmos-sdk/blob/666c345ad23ddda9523cc5cd1b71187d91c26f34/simapp/upgrades.go#L35-L57
	for _, subspace := range app.paramsKeeper.GetSubspaces() {
		switch subspace.Name() {
		case authtypes.ModuleName:
			subspace.WithKeyTable(authtypes.ParamKeyTable()) //nolint:staticcheck
		case banktypes.ModuleName:
			subspace.WithKeyTable(banktypes.ParamKeyTable()) //nolint:staticcheck
		case stakingtypes.ModuleName:
			subspace.WithKeyTable(stakingtypes.ParamKeyTable()) //nolint:staticcheck
		case distrtypes.ModuleName:
			subspace.WithKeyTable(distrtypes.ParamKeyTable()) //nolint:staticcheck
		case slashingtypes.ModuleName:
			subspace.WithKeyTable(slashingtypes.ParamKeyTable()) //nolint:staticcheck
		case govtypes.ModuleName:
			subspace.WithKeyTable(govv1types.ParamKeyTable()) //nolint:staticcheck
		case crisistypes.ModuleName:
			subspace.WithKeyTable(crisistypes.ParamKeyTable()) //nolint:staticcheck
		}
	}

	activation, err := upgrades.FlatUpgrade(chainID)
	if err != nil {
		panic(err)
	}
	app.setUpgradeHandlers(chainID)
	app.setUpgradeStoreLoaders(activation, chainID == "")
}

func (app *NibiruApp) setUpgradeHandlers(chainID string) {
	for _, u := range Upgrades {
		if u.FlatStore != nil {
			if !slices.Contains(u.FlatStore.ChainIDs, chainID) {
				continue
			}
			// A local skip must never clear the plan, including on IAVL.
			app.UpgradeKeeper.SetMandatoryUpgrade(u.UpgradeName)
			// Only the selected flat store may execute this handler.
			store, flat := app.CommitMultiStore().(interface{ SnapshotFormat() uint32 })
			if !flat || store.SnapshotFormat() != snapshot.Format {
				continue
			}
		}
		handler := u.Handler.Handler(
			app.ModuleManager,
			app.Configurator(),
			&app.PublicKeepers,
		)
		app.UpgradeKeeper.SetUpgradeHandler(u.UpgradeName, handler)
		if u.UpgradeName == upgrades.Upgrade2_23_0.UpgradeName {
			// Testnet has already completed v2.22.0. The downgrade check
			// must recognize that historical name. Both names use this one
			// implementation; mainnet upgrades directly from v2.21 to v2.23.
			app.UpgradeKeeper.SetUpgradeHandler("v2.22.0", handler)
		}
	}
}

func (app *NibiruApp) setUpgradeStoreLoaders(activation *upgrades.Upgrade, offline bool) {
	var upgradeInfo upgradetypes.Plan
	// The first flat block uses the imported plan. Later blocks use the
	// committed plan even if upgrade-info.json still names the switch.
	flat, onFlat := app.CommitMultiStore().(interface {
		CommittedValue(string, []byte) ([]byte, error)
		LiveValue(string, []byte) ([]byte, error)
		HasLiveRecords(string) (bool, error)
	})
	if onFlat {
		var err error
		upgradeInfo, err = upgrades.ReadPending(flat.CommittedValue)
		if err != nil {
			panic(fmt.Errorf("read committed flat upgrade: %w", err))
		}
		if upgradeInfo.Name == "" && activation != nil && len(activation.StoreUpgrades.Deleted) != 0 {
			plan, err := upgrades.ReadPending(flat.LiveValue)
			if err != nil {
				panic(fmt.Errorf("read imported upgrade: %w", err))
			}
			if plan.Name == activation.UpgradeName {
				upgradeInfo = plan
			}
		}
	} else if activation == nil {
		var err error
		upgradeInfo, err = app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
		if err != nil {
			panic(fmt.Sprintf("failed to read upgrade info from disk: %s", err.Error()))
		}
	}

	var changes storetypes.StoreUpgrades
	var retiringInertStores bool
	if app.UpgradeKeeper.IsMandatoryUpgrade(upgradeInfo.Name) || !app.UpgradeKeeper.IsSkipHeight(upgradeInfo.Height) {
		for _, u := range Upgrades {
			if upgradeInfo.Name == u.UpgradeName {
				if u.FlatStore != nil && (!onFlat || activation == nil || activation.UpgradeName != u.UpgradeName) {
					break
				}
				changes = u.StoreUpgrades
				_, isV227 := u.Handler.(upgrades.Handler_v2_27)
				retiringInertStores = isV227 && u.UpgradeName == upgrades.Upgrade2_27_0.UpgradeName
				if u.FlatStore != nil {
					retiringInertStores = len(changes.Deleted) != 0
				}
				app.SetStoreLoader(upgradetypes.UpgradeStoreLoader(upgradeInfo.Height, &changes))
				break
			}
		}
	}

	// Check the committed layout before the loader stages any deletions.
	ms, ok := app.CommitMultiStore().(interface {
		LastCommitID() storetypes.CommitID
		GetCommitInfo(int64) (*storetypes.CommitInfo, error)
		StoreKeysByName() map[string]storetypes.StoreKey
	})
	if !ok {
		panic(fmt.Sprintf("cannot verify the store layout of %T", app.CommitMultiStore()))
	}
	mounted := ms.StoreKeysByName()
	// Keep the retired prefixes reserved on subsequent restarts, even
	// when a different upgrade is scheduled.
	retired := upgrades.Handler_v2_27{}.RetiredStoreNames()
	for _, name := range retired {
		if mounted[name] != nil {
			panic(fmt.Sprintf("retired store %s is still mounted", name))
		}
	}
	last := ms.LastCommitID().Version
	if last == 0 {
		return
	}
	info, err := ms.GetCommitInfo(last)
	if err != nil {
		panic(err)
	}
	if retiringInertStores && onFlat && activation != nil && upgradeInfo.Height == last+1 {
		var names []string
		for _, store := range info.StoreInfos {
			names = append(names, store.Name)
		}
		if err := activation.ValidateFlatLayout(names); err != nil {
			panic(err)
		}
	}
	detached := 0
	for _, store := range info.StoreInfos {
		if mounted[store.Name] != nil {
			continue
		}
		// Export and rollback have no chain ID. Preserve the IAVL layout
		// for them without authorizing a switch from a file on disk.
		if offline && !onFlat && !retiringInertStores && slices.Contains(retired, store.Name) {
			app.MountStore(storetypes.NewKVStoreKey(store.Name), storetypes.StoreTypeIAVL)
			continue
		}
		if onFlat && !retiringInertStores && upgradeInfo.Height == last+1 && !slices.Contains(retired, store.Name) &&
			(changes.IsDeleted(store.Name) || slices.ContainsFunc(changes.Renamed, func(rename storetypes.StoreRename) bool {
				return rename.OldKey == store.Name && mounted[rename.NewKey] != nil
			})) {
			continue
		}
		if !retiringInertStores || upgradeInfo.Height != last+1 || !changes.IsDeleted(store.Name) || !slices.Contains(retired, store.Name) {
			panic(fmt.Sprintf("cannot drop %s without a scheduled store deletion at height %d", store.Name, last+1))
		}
		if store.Name == deprecatedIBCFeeStoreKey {
			empty := sha256.Sum256(nil)
			if onFlat {
				found, err := flat.HasLiveRecords(store.Name)
				if err != nil {
					panic(err)
				}
				if found {
					panic("feeibc must be empty before retirement")
				}
			} else if !bytes.Equal(store.CommitId.Hash, empty[:]) {
				panic("feeibc must be empty before retirement")
			}
		}
		detached++
	}
	if retiringInertStores && upgradeInfo.Height == last+1 {
		if detached != len(retired) || len(changes.Deleted) != detached {
			panic("incomplete store retirement layout")
		}
		// A stale local upgrade-info.json cannot authorize a layout change.
		load := upgradetypes.UpgradeStoreLoader(upgradeInfo.Height, &changes)
		app.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
			if err := load(ms); err != nil {
				return err
			}
			ctx := app.NewUncachedContext(true, cmtproto.Header{Height: last, Time: info.Timestamp})
			plan, found := app.UpgradeKeeper.GetUpgradePlan(ctx)
			if !found || plan.Name != upgradeInfo.Name || plan.Height != upgradeInfo.Height {
				return fmt.Errorf("store retirement requires committed upgrade %q at height %d", upgradeInfo.Name, upgradeInfo.Height)
			}
			return nil
		})
	}
}
