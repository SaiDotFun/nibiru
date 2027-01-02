package flatshadow

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/cosmos/iavl"

	entries "github.com/NibiruChain/nibiru/v2/app/upgrades"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/migrate/iavlnode"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// nextUpgradeIDKey is NEXT_ID of the x-upgrade contract.
var nextUpgradeIDKey = []byte("next_id")

// findPlan returns the last height up to latest whose committed plan is name at
// the very next height, or 0. An archive keeps millions of heights, so it skips
// those that provably have the same plan. A height that is not retained ends the
// search.
func findPlan(db dbm.DB, latest int64, name string) (int64, error) {
	for h := latest; h > 0; {
		plan, since, err := planSince(db, h)
		if errors.Is(err, iavl.ErrVersionDoesNotExist) {
			return 0, nil
		} else if err != nil {
			return 0, fmt.Errorf("height %d: %w", h, err)
		}
		if last := plan.Height - 1; plan.Name == name && since <= last && last <= h {
			return last, nil
		}
		h = since - 1
	}
	return 0, nil
}

// planSince returns the committed plan at height, and the first height of a
// range up to height in which every height has that plan.
func planSince(db dbm.DB, height int64) (plan upgradetypes.Plan, since int64, err error) {
	native, err := openPlanTree(db, height, upgradetypes.StoreKey)
	if err != nil {
		return plan, 0, err
	}
	contract, err := native.leaf(upgradeContractKey)
	if err != nil {
		return plan, 0, err
	}
	if contract == nil {
		leaf, err := native.leaf(upgradetypes.PlanKey())
		if err != nil {
			return plan, 0, err
		}
		if leaf == nil {
			since, err = native.absentSince(height)
			return plan, since, err
		}
		err = plan.Unmarshal(leaf.Value)
		return plan, leaf.Version, err
	}

	since = contract.Version
	// Other contracts write to the wasm store in nearly every block.
	prefix := wasmtypes.GetContractStorePrefix(contract.Value)
	read := func(height int64, key []byte) (*iavlnode.Node, error) {
		tree, err := openPlanTree(db, height, wasmtypes.StoreKey)
		if err != nil {
			return nil, err
		}
		return tree.leaf(append(bytes.Clone(prefix), key...))
	}
	pending, err := read(height, pendingUpgradeKey)
	if err != nil {
		return plan, 0, err
	}
	if pending != nil {
		plan, err = entries.DecodePending(pending.Value)
		return plan, max(since, pending.Version), err
	}
	// A missing record leaves no version behind. But the contract writes next_id
	// whenever it writes a new plan. Since then a plan can only have received its
	// height or been removed, so the heights with a plan come first.
	next, err := read(height, nextUpgradeIDKey)
	if err != nil {
		return plan, 0, err
	}
	if next == nil {
		return plan, height, nil
	}
	low, high := max(since, next.Version), height
	for low < high {
		mid := low + (high-low)/2
		pending, err := read(mid, pendingUpgradeKey)
		// Heights below one that is not retained cannot be searched.
		if err != nil && !errors.Is(err, iavl.ErrVersionDoesNotExist) {
			return plan, 0, err
		} else if err != nil || pending != nil {
			low = mid + 1
		} else {
			high = mid
		}
	}
	return plan, low, nil
}

// planTree reads single records of one store at one height, and checks every
// node it reads against the root in the commit info.
type planTree struct {
	db     dbm.DB
	prefix string
	root   []byte // nil when the store is empty
}

func openPlanTree(db dbm.DB, height int64, store string) (planTree, error) {
	t := planTree{db: db, prefix: "s/k:" + store + "/"}
	raw, err := db.Get([]byte(fmt.Sprintf("s/%d", height)))
	if err != nil {
		return t, err
	}
	// A snapshot restore starts with a single commit, and pruning removes roots.
	root, err := db.Get(binary.BigEndian.AppendUint64([]byte(t.prefix+"r"), uint64(height)))
	if err != nil {
		return t, err
	}
	if raw == nil || root == nil {
		return t, iavl.ErrVersionDoesNotExist
	}
	var info types.CommitInfo
	if err := info.Unmarshal(raw); err != nil {
		return t, fmt.Errorf("%w: commit info: %w", flat.ErrCorrupt, err)
	}
	if len(root) == 0 {
		return t, nil
	}
	for _, entry := range info.StoreInfos {
		if entry.Name == store && bytes.Equal(entry.CommitId.Hash, root) {
			t.root = root
			return t, nil
		}
	}
	return t, fmt.Errorf("%w: the commit info lacks the root of store %q", flat.ErrCorrupt, store)
}

func (t planTree) node(hash []byte) (iavlnode.Node, error) {
	raw, err := t.db.Get(append([]byte(t.prefix+"n"), hash...))
	if err != nil {
		return iavlnode.Node{}, err
	}
	return iavlnode.Decode(raw, hash)
}

// Removing the plan can promote an old child to the root. Its version
// says nothing about when the plan disappeared. IAVL v0.20 records each
// removed leaf under o<last version><first version><hash>. The last such
// entry before height bounds the last possible retained plan.
func (t planTree) absentSince(height int64) (since int64, err error) {
	prefix := []byte(t.prefix + "o")
	it, err := t.db.ReverseIterator(prefix, binary.BigEndian.AppendUint64(bytes.Clone(prefix), uint64(height)))
	if err != nil {
		return 0, err
	}
	defer func() { err = errors.Join(err, it.Close()) }()
	if !it.Valid() {
		return 1, it.Error()
	}
	key := it.Key()[len(prefix):]
	if len(key) != 8+8+32 {
		return 0, fmt.Errorf("%w: invalid IAVL orphan key", flat.ErrCorrupt)
	}
	return int64(binary.BigEndian.Uint64(key)) + 1, nil
}

// leaf returns the record of key, or nil.
func (t planTree) leaf(key []byte) (*iavlnode.Node, error) {
	for hash := t.root; hash != nil; {
		n, err := t.node(hash)
		if err != nil {
			return nil, err
		}
		switch {
		case n.Height == 0 && bytes.Equal(n.Key, key):
			return &n, nil
		case n.Height == 0:
			return nil, nil
		case bytes.Compare(key, n.Key) < 0:
			hash = n.Left
		default:
			hash = n.Right
		}
	}
	return nil, nil
}
