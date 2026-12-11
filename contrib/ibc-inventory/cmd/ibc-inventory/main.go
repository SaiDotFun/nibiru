package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"

	inventory "github.com/NibiruChain/nibiru/v2/contrib/ibc-inventory"
)

func main() {
	height := flag.Int64("height", 0, "committed block height of the genesis export on stdin")
	flag.Parse()
	if flag.NArg() != 0 {
		flag.Usage()
		os.Exit(2)
	}
	if err := run(*height); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(height int64) error {
	report, err := inventory.ReadGenesis(os.Stdin, height)
	if err != nil {
		return err
	}
	return json.NewEncoder(os.Stdout).Encode(report)
}
