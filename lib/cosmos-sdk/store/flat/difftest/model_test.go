package difftest

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGenerateIsDeterministicAndCoversCases(t *testing.T) {
	cfg := Config{Blocks: 200, Stores: 3, Upgrades: true}
	s := Generate(7, cfg)
	require.Equal(t, s, Generate(7, cfg))

	var added, renamed, deleted, restarts, reverts, empty, deletes int
	for _, b := range s.Blocks {
		if b.Restart {
			restarts++
		}
		if b.Upgrades != nil {
			added += len(b.Upgrades.Added)
			renamed += len(b.Upgrades.Renamed)
			deleted += len(b.Upgrades.Deleted)
		}
		for _, tx := range b.Txs {
			if tx.Revert {
				reverts++
			}
			for _, op := range tx.Ops {
				if op.Delete {
					deletes++
				} else if len(op.Value) == 0 {
					empty++
				}
			}
		}
	}
	for name, n := range map[string]int{
		"added": added, "renamed": renamed, "deleted": deleted, "restarts": restarts,
		"reverts": reverts, "empty values": empty, "deletes": deletes,
	} {
		require.NotZero(t, n, name)
	}
}

func TestModel(t *testing.T) {
	set := func(k, v string) Op { return Op{Store: "a", Key: []byte(k), Value: []byte(v)} }
	m := NewModel(Script{InitialHeight: 5, InitialStores: []string{"a"}, Blocks: []Block{
		{Txs: []Tx{{Ops: []Op{set("x", "1"), set("y", "")}}, {Ops: []Op{set("x", "2")}, Revert: true}}},
		{Txs: []Tx{{Ops: []Op{{Store: "a", Key: []byte("y"), Delete: true}}}}},
	}})
	require.EqualValues(t, 6, m.Tip())
	require.Equal(t, State{"a": {"x": []byte("1"), "y": {}}}, m.At(5))
	require.Equal(t, State{"a": {"x": []byte("1")}}, m.At(6))
	require.Equal(t, m.At(5), m.Before(6))
	require.Equal(t, [][]byte{[]byte("x"), []byte("y")}, m.Keys)
}
