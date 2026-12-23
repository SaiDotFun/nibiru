//go:build pebbledb

package main

import (
	dbm "github.com/NibiruChain/nibiru/v2/lib/third_party/cometbft-db"
	"github.com/cockroachdb/pebble"
)

func init() {
	openers["pebbledb"] = func(name, dir string) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: true})
	}
}
