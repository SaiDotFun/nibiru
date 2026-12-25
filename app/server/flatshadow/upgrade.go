package flatshadow

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var (
	// upgradeContractKey is contractAddressKey of x/upgrade/keeper.
	upgradeContractKey = []byte{0x04}
	// pendingUpgradeKey is PENDING of the x-upgrade contract.
	pendingUpgradeKey = []byte("pending")

	errUpgradePlanned = errors.New("a chain upgrade is planned")
)

// refuseUpgrade fails if a chain upgrade is planned at height. Its changes to the
// set of stores are not tested together with a switch. The state in appDB gives
// every node the same answer. The file exists only on a node that has tried to
// run the block.
func (s *Shadow) refuseUpgrade(appDB dbm.DB, height int64) error {
	if height == 0 { // no switch, and also the height of an empty plan
		return nil
	}
	plan, err := committedPlan(appDB)
	if err != nil {
		return fmt.Errorf("read the upgrade plan: %w", err)
	}
	if plan.Height != height {
		raw, err := os.ReadFile(filepath.Join(s.dataDir, upgradetypes.UpgradeInfoFilename))
		if errors.Is(err, os.ErrNotExist) {
			return nil
		} else if err != nil {
			return err
		}
		plan = upgradetypes.Plan{}
		if err := json.Unmarshal(raw, &plan); err != nil {
			return fmt.Errorf("%s: %w", upgradetypes.UpgradeInfoFilename, err)
		}
	}
	if plan.Height == height {
		return fmt.Errorf("--%s: %w: upgrade %q runs at height %d; choose a later height, the same on all validators",
			SwitchFlag, errUpgradePlanned, plan.Name, height)
	}
	return nil
}

// planned takes the answer of refuseUpgrade for the status of a running node,
// which can prune the height that is being read. If the read failed, it repeats
// the last answer, unless reads keep failing.
func (s *Shadow) planned(err error) error {
	if err == nil || errors.Is(err, errUpgradePlanned) {
		s.lastPlan, s.planReadAt = err, time.Now()
	} else if time.Since(s.planReadAt) < statusStale {
		return s.lastPlan
	}
	return err
}

// committedPlan returns the planned chain upgrade in the last committed state of
// an application.db, or a zero plan. It only reads, also beside a running node.
// It is GetUpgradePlan of x/upgrade/keeper without an application and its Wasm VM.
// shortcut: reads the contract's record directly, change it when a migration of
// the contract moves the record.
func committedPlan(db dbm.DB) (plan upgradetypes.Plan, err error) {
	height := rootmulti.GetLatestVersion(db)
	if height == 0 {
		return plan, nil
	}
	return planAt(db, height)
}

func planAt(db dbm.DB, height int64) (upgradetypes.Plan, error) {
	return readPlan(db, height, "", nil)
}

func readPlan(db dbm.DB, height int64, name string, done *int64) (plan upgradetypes.Plan, err error) {
	defer func() {
		// IAVL panics if a running node prunes the height meanwhile.
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	upgradeKey, wasmKey := types.NewKVStoreKey(upgradetypes.StoreKey), types.NewKVStoreKey(wasmtypes.StoreKey)
	store := rootmulti.NewStore(db, log.NewNopLogger())
	store.SetIAVLDisableFastNode(true) // loading must not build the fast index
	store.SetLazyLoading(true)
	store.MountStoreWithDB(upgradeKey, types.StoreTypeIAVL, nil)
	store.MountStoreWithDB(wasmKey, types.StoreTypeIAVL, nil)
	// LoadVersion checks the complete historical layout. The two stores
	// above are required even if the commit metadata omits one of them.
	info, err := store.GetCommitInfo(height)
	if err != nil {
		return plan, err
	}
	for _, entry := range info.StoreInfos {
		if entry.Name != upgradeKey.Name() && entry.Name != wasmKey.Name() {
			store.MountStoreWithDB(types.NewKVStoreKey(entry.Name), types.StoreTypeIAVL, nil)
		}
	}
	if err := store.LoadVersion(height); err != nil {
		return plan, err
	}
	upgrades := store.GetCommitKVStore(upgradeKey)
	contract := upgrades.Get(upgradeContractKey)
	if done != nil {
		// Both the native keeper and the contract key completions by height then name.
		// The contract uses a length-prefixed namespace and a length-prefixed u64.
		var records types.KVStore = upgrades
		prefix := []byte{upgradetypes.DoneByte}
		if contract != nil {
			records = store.GetCommitKVStore(wasmKey)
			prefix = append(wasmtypes.GetContractStorePrefix(contract), []byte("\x00\x09completed\x00\x08")...)
		}
		it := types.KVStorePrefixIterator(records, prefix)
		defer it.Close()
		for ; it.Valid(); it.Next() {
			key := it.Key()[len(prefix):]
			if len(key) < 9 {
				return plan, fmt.Errorf("invalid upgrade completion key")
			}
			if string(key[8:]) == name {
				*done = int64(binary.BigEndian.Uint64(key[:8]))
				if *done < 2 || *done > height {
					return plan, fmt.Errorf("invalid completed height %d", *done)
				}
				break
			}
		}
	}
	if contract == nil {
		return plan, plan.Unmarshal(upgrades.Get(upgradetypes.PlanKey()))
	}
	raw := store.GetCommitKVStore(wasmKey).Get(append(wasmtypes.GetContractStorePrefix(contract), pendingUpgradeKey...))
	if raw == nil {
		return plan, nil
	}
	var pending struct {
		Name   string `json:"name"`
		Info   string `json:"info"`
		Height *int64 `json:"block_height,string"` // null until a planned time has a height
	}
	if err := json.Unmarshal(raw, &pending); err != nil {
		return plan, fmt.Errorf("x-upgrade contract: %w", err)
	}
	if pending.Height != nil {
		plan.Name, plan.Height, plan.Info = pending.Name, *pending.Height, pending.Info
	}
	return plan, nil
}
