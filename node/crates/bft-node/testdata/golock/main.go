// Command golock opens a database as the Go node does, prints "open" or the
// error, and keeps it open until standard input closes.
//
//	go run -tags pebbledb ./node/crates/bft-node/testdata/golock BACKEND DIRECTORY
package main

import (
	"fmt"
	"io"
	"os"

	dbm "github.com/cometbft/cometbft-db"
)

func main() {
	db, err := dbm.NewDB("blockstore", dbm.BackendType(os.Args[1]), os.Args[2])
	if err != nil {
		fmt.Println(err)
		return
	}
	defer db.Close()
	fmt.Println("open")
	_, _ = io.Copy(io.Discard, os.Stdin)
}
