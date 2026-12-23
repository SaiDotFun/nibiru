//go:build flatbench && pebbledb

// goflat commits blocks sent on stdin to the Go flat store and reports how long
// each took. Driven by ../run.py, which describes the format. It needs
// store/flat/multi, which is on ud/rome-f4, so the tag keeps it out of builds.
//
//	goflat DIR STORE...
package main

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	dbm "github.com/cometbft/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/flat/multi"
	"github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

type write struct {
	store      types.StoreKey
	key, value []byte
}

func main() {
	if err := run(os.Args[1], os.Args[2:]); err != nil {
		fmt.Fprintln(os.Stderr, "goflat:", err)
		os.Exit(1)
	}
}

func run(dir string, names []string) (err error) {
	db, err := dbm.NewPebbleDB("flat", dir)
	if err != nil {
		return err
	}
	store := multi.NewStore(db.DB(), log.NewNopLogger())
	defer func() { err = errors.Join(err, store.Close(), db.Close()) }()
	keys := make([]types.StoreKey, len(names))
	for i, name := range names {
		keys[i] = types.NewKVStoreKey(name)
		store.MountStoreWithDB(keys[i], types.StoreTypeIAVL, nil)
	}
	if err := store.LoadLatestVersion(); err != nil {
		return err
	}
	input := bufio.NewReader(os.Stdin)
	for {
		block, err := readBlock(input, keys)
		if errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return err
		}
		start := time.Now()
		for _, w := range block {
			store.GetCommitKVStore(w.store).Set(w.key, w.value)
		}
		id := store.Commit()
		took := time.Since(start).Nanoseconds()
		fmt.Printf("%d %d %x\n", took, took, id.Hash) // on disk when Commit returns
	}
}

func readBlock(input io.Reader, stores []types.StoreKey) ([]write, error) {
	var head [9]byte // the first byte asks to wait for the disk, as Commit does
	if _, err := io.ReadFull(input, head[:]); err != nil {
		return nil, err
	}
	rest := make([]byte, binary.BigEndian.Uint32(head[5:]))
	if _, err := io.ReadFull(input, rest); err != nil {
		return nil, err
	}
	block := make([]write, binary.BigEndian.Uint32(head[1:]))
	for i := range block {
		key, value := 4+int(rest[1]), int(binary.BigEndian.Uint16(rest[2:]))
		block[i] = write{stores[rest[0]], rest[4:key], rest[key : key+value]}
		rest = rest[key+value:]
	}
	return block, nil
}
