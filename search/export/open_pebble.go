//go:build pebbledb

package main

import (
	"github.com/cockroachdb/pebble"
	dbm "github.com/cometbft/cometbft-db"
)

func init() {
	openers["pebbledb"] = func(name, dir string) (dbm.DB, error) {
		return dbm.NewPebbleDBWithOpts(name, dir, &pebble.Options{ReadOnly: true})
	}
}
