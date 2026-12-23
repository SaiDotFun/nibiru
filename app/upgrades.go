package app

import (
	"fmt"
	"slices"

	cmtproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/baseapp"
	_ "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/client/docs/statik"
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

func (app *NibiruApp) setupUpgrades() {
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

	app.setUpgradeHandlers()
	app.setUpgradeStoreLoaders()
}

func (app *NibiruApp) setUpgradeHandlers() {
	for _, u := range Upgrades {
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

// layoutStore is the part of a commit multistore that the store retirement
// check reads.
type layoutStore interface {
	StoreKeysByName() map[string]storetypes.StoreKey
	LastCommitID() storetypes.CommitID
	GetCommitInfo(ver int64) (*storetypes.CommitInfo, error)
}

// setUpgradeStoreLoaders sets the store loader of the scheduled upgrade and
// guards every store deletion. A store that is in the last commit but not
// mounted is dropped only at the height of an upgrade whose StoreUpgrades
// delete it, and only once that plan is committed on chain. Dropped stores
// are detached, not scanned: the next commit leaves out their roots, and the
// old trees stay on disk until a clean restore. feeibc is the exception: it
// is mounted to prove it holds no keys, then deleted.
func (app *NibiruApp) setUpgradeStoreLoaders() {
	upgradeInfo, err := app.UpgradeKeeper.ReadUpgradeInfoFromDisk()
	if err != nil {
		panic(fmt.Sprintf("failed to read upgrade info from disk: %s", err.Error()))
	}

	var running *upgrades.Upgrade
	if !app.UpgradeKeeper.IsSkipHeight(upgradeInfo.Height) {
		for i := range Upgrades {
			if upgradeInfo.Name == Upgrades[i].UpgradeName {
				running = &Upgrades[i]
				break
			}
		}
	}

	ms, ok := app.CommitMultiStore().(layoutStore)
	if !ok {
		panic(fmt.Sprintf("store retirement check: %T does not report its store layout", app.CommitMultiStore()))
	}
	// A store an upgrade deleted must never be mounted again: it would load
	// empty at version 0. The inert stores count even before their upgrade
	// is listed, since this binary already leaves them out.
	retired := upgrades.InertStoreRetirement{}.RetiredStoreNames()
	deleted := slices.Clone(retired)
	for _, u := range Upgrades {
		deleted = append(deleted, u.StoreUpgrades.Deleted...)
	}
	for _, name := range deleted {
		if ms.StoreKeysByName()[name] != nil {
			panic(fmt.Sprintf("deleted store %s is still mounted", name))
		}
	}
	var load baseapp.StoreLoader
	if running != nil {
		load = upgradetypes.UpgradeStoreLoader(upgradeInfo.Height, &running.StoreUpgrades)
		app.SetStoreLoader(load)
	}

	last := ms.LastCommitID().Version
	if last == 0 {
		return
	}
	info, err := ms.GetCommitInfo(last)
	if err != nil {
		panic(err)
	}
	upgrading := running != nil && upgradeInfo.Height == last+1
	detached := map[string]bool{}
	for _, store := range info.StoreInfos {
		if ms.StoreKeysByName()[store.Name] != nil {
			continue
		}
		if !upgrading || !running.StoreUpgrades.IsDeleted(store.Name) {
			panic(fmt.Sprintf("cannot drop %s without a scheduled store deletion at height %d", store.Name, last+1))
		}
		detached[store.Name] = true
	}
	if !upgrading {
		return
	}
	if _, inert := running.Handler.(upgrades.InertStoreRetirement); inert {
		// feeibc may already be gone: the IBC retirement also deletes it.
		for _, name := range retired {
			if !detached[name] && name != deprecatedIBCFeeStoreKey {
				panic("incomplete store retirement layout")
			}
		}
	}
	if len(detached) == 0 {
		return
	}
	// A stale local upgrade-info.json cannot authorize a layout change.
	app.SetStoreLoader(func(ms sdk.CommitMultiStore) error {
		if detached[deprecatedIBCFeeStoreKey] {
			// Mounted only to read it; the scheduled deletion then removes it.
			if err := requireEmptyStore(ms, last, deprecatedIBCFeeStoreKey); err != nil {
				return err
			}
		}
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

// requireEmptyStore mounts the committed store name, loads version, and
// fails if the store holds any key. It reads through the multistore, so it
// does not depend on how the engine hashes an empty store.
func requireEmptyStore(ms sdk.CommitMultiStore, version int64, name string) error {
	key := storetypes.NewKVStoreKey(name)
	ms.MountStoreWithDB(key, storetypes.StoreTypeIAVL, nil)
	if err := ms.LoadVersion(version); err != nil {
		return err
	}
	it := ms.GetKVStore(key).Iterator(nil, nil)
	defer it.Close()
	if it.Valid() {
		return fmt.Errorf("%s must be empty before retirement", name)
	}
	return nil
}
