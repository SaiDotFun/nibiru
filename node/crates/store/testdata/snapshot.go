// Writes a format 4 snapshot with the Go snapshot stream, for the Rust store to
// restore, or restores the one that Rust wrote. From the repo root:
//
//	go run ./node/crates/store/testdata/snapshot.go write node/crates/store/testdata/snapshot
//	go run ./node/crates/store/testdata/snapshot.go read FILE
//
// read prints the app hash of the records, computed by Go.
package main

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/snapshots/types"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/lthash"
	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

const height = 77

func main() {
	if len(os.Args) != 3 {
		check(errors.New("usage: snapshot.go write|read FILE"))
	}
	if os.Args[1] == "write" {
		check(os.WriteFile(os.Args[2], write(), 0o600))
	}
	bz, err := os.ReadFile(os.Args[2])
	check(err)
	fmt.Printf("%x\n", read(bz))
}

func write() []byte {
	ch := make(chan io.ReadCloser, 1)
	go func() {
		w := snapshots.NewStreamWriter(ch)
		for _, store := range []string{"acc", "bank", "empty", "wasm"} {
			check(w.WriteMsg(&types.SnapshotItem{Item: &types.SnapshotItem_Store{
				Store: &types.SnapshotStoreItem{Name: store},
			}}))
			for i := 0; i < 300 && store != "empty"; i++ {
				check(w.WriteMsg(&types.SnapshotItem{Item: &types.SnapshotItem_KV{
					KV: &types.SnapshotKVItem{
						Key:   append([]byte{0, byte(i >> 8)}, byte(i), 0),
						Value: bytes.Repeat([]byte(store), i%5),
					},
				}}))
			}
		}
		check(w.WriteMsg(&types.SnapshotItem{Item: &types.SnapshotItem_Extension{
			Extension: &types.SnapshotExtensionMeta{Name: "wasm", Format: 1},
		}}))
		for _, code := range []string{"code one", "code two"} {
			check(types.WriteExtensionPayload(w, []byte(code)))
		}
		check(w.Close())
	}()
	bz, err := io.ReadAll(snapshots.NewChunkReader(ch))
	check(err)
	return bz
}

func read(bz []byte) []byte {
	ch := make(chan io.ReadCloser, 1)
	ch <- io.NopCloser(bytes.NewReader(bz))
	close(ch)
	r, err := snapshots.NewStreamReader(ch)
	check(err)
	info := storetypes.CommitInfo{Version: height}
	var store *lthash.Builder
	var name string
	end := func() {
		if store != nil {
			sum := store.Summary()
			hash := sum.Checksum()
			info.StoreInfos = append(info.StoreInfos, storetypes.StoreInfo{
				Name: name, CommitId: storetypes.CommitID{Version: height, Hash: hash[:]},
			})
		}
	}
	for {
		var next types.SnapshotItem
		err := r.ReadMsg(&next)
		if errors.Is(err, io.EOF) {
			break
		}
		check(err)
		switch item := next.Item.(type) {
		case *types.SnapshotItem_Store:
			end()
			name = item.Store.Name
			store = lthash.NewBuilder(name)
		case *types.SnapshotItem_KV:
			check(store.Add(item.KV.Key, item.KV.Value))
		}
	}
	end()
	return info.Hash()
}

func check(err error) {
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
