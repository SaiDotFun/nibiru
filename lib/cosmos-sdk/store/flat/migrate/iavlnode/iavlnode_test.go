package iavlnode

import (
	"bytes"
	"fmt"
	"testing"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/NibiruChain/nibiru/v2/lib/third_party/iavl"
	"github.com/stretchr/testify/require"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat"
)

// Every node the IAVL library writes decodes, and no single changed, missing or
// extra byte that matters goes unnoticed.
func TestDecodeNodesWrittenByIAVL(t *testing.T) {
	db := dbm.NewMemDB()
	tree, err := iavl.NewMutableTree(db, 100, true)
	require.NoError(t, err)
	want := map[string]string{}
	for i := range 40 {
		key, value := fmt.Sprintf("key%02d", i), string(bytes.Repeat([]byte{byte(i)}, i))
		_, err := tree.Set([]byte(key), []byte(value))
		require.NoError(t, err)
		want[key] = value
	}
	_, _, err = tree.SaveVersion()
	require.NoError(t, err)

	it, err := db.Iterator([]byte("n"), []byte("o"))
	require.NoError(t, err)
	defer it.Close()
	branches := 0
	for ; it.Valid(); it.Next() {
		hash, raw := it.Key()[1:], it.Value()
		n, err := Decode(raw, hash)
		require.NoError(t, err)
		if n.Height > 0 {
			branches++
		} else {
			require.Equal(t, want[string(n.Key)], string(n.Value))
			delete(want, string(n.Key))
			sum := LeafHash(1, n.Key, n.Value)
			require.Equal(t, hash, sum[:])
			for i := range raw {
				bad := bytes.Clone(raw)
				bad[i] ^= 1
				_, err := Decode(bad, hash)
				require.ErrorIs(t, err, flat.ErrCorrupt)
			}
		}
		for i := range raw {
			_, err := Decode(raw[:i], hash)
			require.ErrorIs(t, err, flat.ErrCorrupt)
		}
		_, err = Decode(append(bytes.Clone(raw), 0), hash)
		require.ErrorIs(t, err, flat.ErrCorrupt)
	}
	require.NoError(t, it.Error())
	require.Empty(t, want)
	require.Equal(t, 39, branches)
}
