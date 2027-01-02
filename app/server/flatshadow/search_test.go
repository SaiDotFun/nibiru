package flatshadow

import (
	"encoding/binary"
	"fmt"
	"math/rand"
	"testing"

	dbm "github.com/cometbft/cometbft-db"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/rootmulti"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
	upgradetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/x/upgrade/types"
	wasmtypes "github.com/NibiruChain/nibiru/v2/x/wasm/types"
)

// planChain writes what x/upgrade and its contract write, without an app, so
// that a test can have thousands of heights.
type planChain struct {
	t             *testing.T
	db            dbm.DB
	store         *rootmulti.Store
	upgrade, wasm types.KVStore
	height        int64 // of the block being written
	contract      bool
	nextID        uint64
}

var planContract = append(make([]byte, 31), 5)

func newPlanChain(t *testing.T) *planChain {
	c := &planChain{t: t, db: dbm.NewMemDB(), height: 1}
	c.store = rootmulti.NewStore(c.db, log.NewNopLogger())
	c.store.SetIAVLDisableFastNode(true)
	upgrade, wasm := types.NewKVStoreKey(upgradetypes.StoreKey), types.NewKVStoreKey(wasmtypes.StoreKey)
	c.store.MountStoreWithDB(upgrade, types.StoreTypeIAVL, nil)
	c.store.MountStoreWithDB(wasm, types.StoreTypeIAVL, nil)
	require.NoError(t, c.store.LoadLatestVersion())
	c.upgrade, c.wasm = c.store.GetCommitKVStore(upgrade), c.store.GetCommitKVStore(wasm)
	c.upgrade.Set([]byte{upgradetypes.VersionMapByte, 1}, []byte{1})
	return c
}

func (c *planChain) key(name string) []byte {
	return append(wasmtypes.GetContractStorePrefix(planContract), name...)
}

// commit ends a block in which both neighbors of the contract were written.
func (c *planChain) commit() {
	for _, last := range []byte{4, 6} {
		key := append(wasmtypes.GetContractStorePrefix(append(make([]byte, 31), last)), "busy"...)
		c.wasm.Set(key, binary.BigEndian.AppendUint64(nil, uint64(c.height)))
	}
	require.Equal(c.t, c.height, c.store.Commit().Version)
	c.height++
}

func (c *planChain) setPending(name string, height int64) {
	value := "null"
	if height != 0 {
		value = fmt.Sprintf(`"%d"`, height)
	}
	c.wasm.Set(c.key("pending"), []byte(fmt.Sprintf(`{"id":"%d","name":%q,"block_height":%s,"info":""}`, c.nextID, name, value)))
}

// schedule plans name at height, or at a height that is not known yet for 0.
func (c *planChain) schedule(name string, height int64) {
	if c.contract {
		c.nextID++
		c.wasm.Set(c.key("next_id"), []byte(fmt.Sprint(c.nextID)))
		c.setPending(name, height)
		return
	}
	raw, err := (&upgradetypes.Plan{Name: name, Height: height}).Marshal()
	require.NoError(c.t, err)
	c.upgrade.Set(upgradetypes.PlanKey(), raw)
}

func (c *planChain) clear() {
	if c.contract {
		c.wasm.Delete(c.key("pending"))
	} else {
		c.upgrade.Delete(upgradetypes.PlanKey())
	}
}

// migrate moves the plan to the contract, as the v2.27 upgrade does.
func (c *planChain) migrate(name string, height int64) {
	c.upgrade.Delete(upgradetypes.PlanKey())
	c.upgrade.Set(upgradeContractKey, planContract)
	c.contract, c.nextID = true, 1
	c.wasm.Set(c.key("config"), []byte("{}"))
	c.wasm.Set(c.key("next_id"), []byte("1"))
	c.wasm.Set(c.key("protocol_version"), []byte("1"))
	if height != 0 {
		c.setPending(name, height)
	}
}

// The search must agree with a read of every height, from any latest height.
func TestActivationSearchReadsEveryPlan(t *testing.T) {
	found := 0
	for seed := range int64(30) {
		c, rng := newPlanChain(t), rand.New(rand.NewSource(seed))
		var name string  // of the plan
		var height int64 // 0 while a planned time has no height
		planned := false
		for c.height <= 60 {
			switch op := rng.Intn(12); {
			case op < 2:
				name, planned = []string{"next", "other"}[rng.Intn(2)], true
				height = c.height + 1 + rng.Int63n(5)
				if c.contract && rng.Intn(2) == 0 {
					height = 0
				}
				c.schedule(name, height)
			case op == 2:
				c.clear()
				planned = false
			case planned && height == 0 && op < 6: // the planned time has come
				height = c.height + 2
				c.setPending(name, height)
			case planned && height == c.height: // skipped
				c.clear()
				planned = false
			}
			if c.height == 25 {
				if !planned {
					height = 0
				}
				c.migrate(name, height)
			}
			c.commit()
		}
		want := int64(0) // the last match so far
		for latest := int64(1); latest < c.height; latest++ {
			plan, err := planAt(c.db, latest)
			require.NoError(t, err)
			if plan.Name == "next" && plan.Height == latest+1 {
				want = latest
			}
			got, err := findPlan(c.db, latest, "next")
			require.NoError(t, err)
			require.Equal(t, want, got, "seed %d, latest height %d", seed, latest)
			if want != 0 {
				found++
			}
		}
	}
	require.NotZero(t, found)
}

type countedDB struct {
	dbm.DB
	gets int
}

func (db *countedDB) Get(key []byte) ([]byte, error) {
	db.gets++
	return db.DB.Get(key)
}

// An archive that has no plan due must not read each of its heights.
func TestActivationSearchOnAnArchive(t *testing.T) {
	const heights = 4000
	for _, contract := range []bool{false, true} {
		t.Run(fmt.Sprintf("contract=%t", contract), func(t *testing.T) {
			c := newPlanChain(t)
			if contract {
				c.migrate("", 0)
			}
			for c.height <= heights {
				switch c.height {
				case 100:
					c.schedule("other", 200)
				case 200, 700:
					c.clear()
				case 500:
					c.schedule("next", 900)
				}
				c.commit()
			}
			db := &countedDB{DB: c.db}
			found, err := findPlan(db, heights, "next")
			require.NoError(t, err)
			require.Zero(t, found, "the plan was canceled")
			t.Logf("%d reads for %d heights", db.gets, heights)
			require.Less(t, db.gets, heights/4)
		})
	}
}

func TestActivationSearchStopsWhereHistoryEnds(t *testing.T) {
	root := func(height int64) []byte {
		return binary.BigEndian.AppendUint64([]byte("s/k:"+upgradetypes.StoreKey+"/r"), uint64(height))
	}
	for name, missing := range map[string]func(int64) []byte{
		"pruned":   root,
		"restored": func(height int64) []byte { return []byte(fmt.Sprintf("s/%d", height)) },
	} {
		t.Run(name, func(t *testing.T) {
			c := newPlanChain(t)
			c.schedule("next", 4)
			for range 3 {
				c.commit()
			}
			c.clear()
			for range 6 {
				c.commit()
			}
			found, err := findPlan(c.db, 9, "next")
			require.NoError(t, err)
			require.EqualValues(t, 3, found)
			for height := int64(1); height <= 3; height++ {
				require.NoError(t, c.db.Delete(missing(height)))
			}
			found, err = findPlan(c.db, 9, "next")
			require.NoError(t, err)
			require.Zero(t, found)
		})
	}
}

// Damage must stop the node, not look like the absence of a plan.
func TestActivationSearchRefusesDamage(t *testing.T) {
	c := newPlanChain(t)
	c.schedule("next", 50)
	c.commit()
	tree, err := openPlanTree(c.db, 1, upgradetypes.StoreKey)
	require.NoError(t, err)
	key := append([]byte(tree.prefix+"n"), tree.root...)
	raw, err := c.db.Get(key)
	require.NoError(t, err)
	raw = append([]byte(nil), raw...)
	raw[len(raw)-1] ^= 1
	require.NoError(t, c.db.Set(key, raw))
	_, err = findPlan(c.db, 1, "next")
	require.ErrorContains(t, err, "does not match its hash")
}
