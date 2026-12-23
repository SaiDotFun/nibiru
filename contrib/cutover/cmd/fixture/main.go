package main

import (
	"flag"
	"log"
	"os"

	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"

	"github.com/NibiruChain/nibiru/v2/contrib/cutover"
	"github.com/NibiruChain/nibiru/v2/contrib/cutover/internal/fixture"
)

func main() {
	height := flag.Int64("height", 1, "committed fixture height (1 or 2)")
	flag.Parse()

	if err := run(*height); err != nil {
		log.Fatal(err)
	}
}

func run(height int64) error {
	db := dbm.NewMemDB()
	defer db.Close()

	source, err := fixture.New(db)
	if err != nil {
		return err
	}
	return cutover.Export(os.Stdout, source, height, []string{"wasm", "empty", "bank"})
}
