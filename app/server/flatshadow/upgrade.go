package flatshadow

import (
	"encoding/binary"
	"fmt"

	dbm "github.com/cometbft/cometbft-db"

	entries "github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	tmproto "github.com/NibiruChain/nibiru/v2/bft/proto/tendermint/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	stakingtypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/staking/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

var (
	// upgradeContractKey is contractAddressKey of x/upgrade/keeper.
	upgradeContractKey = []byte{0x04}
	// pendingUpgradeKey is PENDING of the x-upgrade contract.
	pendingUpgradeKey = []byte("pending")
)

func planAt(db dbm.DB, height int64) (upgradetypes.Plan, error) {
	return readPlan(db, height, "", nil)
}

// headerAt is the block header that staking keeps in the state at height. The
// caller must check it against a block ID.
func headerAt(db dbm.DB, height int64) (header tmproto.Header, err error) {
	defer func() {
		if p := recover(); p != nil { // IAVL panics on a damaged node
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	key := types.NewKVStoreKey(stakingtypes.StoreKey)
	store, err := loadAt(db, height, key)
	if err != nil {
		return header, err
	}
	raw := store.GetCommitKVStore(key).Get(stakingtypes.GetHistoricalInfoKey(height))
	if raw == nil {
		return header, fmt.Errorf("no staking history at %d", height)
	}
	var info stakingtypes.HistoricalInfo
	err = info.Unmarshal(raw)
	return info.Header, err
}

// loadAt opens every store of the commit at height without writing.
func loadAt(db dbm.DB, height int64, required ...*types.KVStoreKey) (*rootmulti.Store, error) {
	store := rootmulti.NewStore(db, log.NewNopLogger())
	store.SetIAVLDisableFastNode(true) // loading must not build the fast index
	store.SetLazyLoading(true)
	mounted := make(map[string]bool)
	for _, key := range required {
		store.MountStoreWithDB(key, types.StoreTypeIAVL, nil)
		mounted[key.Name()] = true
	}
	// LoadVersion checks the complete historical layout. The stores above
	// are required even if the commit metadata omits one of them.
	info, err := store.GetCommitInfo(height)
	if err != nil {
		return nil, err
	}
	for _, entry := range info.StoreInfos {
		if !mounted[entry.Name] {
			store.MountStoreWithDB(types.NewKVStoreKey(entry.Name), types.StoreTypeIAVL, nil)
		}
	}
	return store, store.LoadVersion(height)
}

func readPlan(db dbm.DB, height int64, name string, done *int64) (plan upgradetypes.Plan, err error) {
	defer func() {
		// IAVL panics if a running node prunes the height meanwhile.
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	upgradeKey, wasmKey := types.NewKVStoreKey(upgradetypes.StoreKey), types.NewKVStoreKey(wasmtypes.StoreKey)
	store, err := loadAt(db, height, upgradeKey, wasmKey)
	if err != nil {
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
	return entries.ReadPending(func(name string, key []byte) ([]byte, error) {
		if name == upgradeKey.Name() {
			return upgrades.Get(key), nil
		}
		return store.GetCommitKVStore(wasmKey).Get(key), nil
	})
}
