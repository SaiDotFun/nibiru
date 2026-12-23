package main

import (
	"errors"

	"github.com/NibiruChain/nibiru/v2/bft/libs/log"

	storetypes "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/store/types"
)

// openFlat opens the flat store in a node home.
func openFlat(_ string, _ log.Logger) (storetypes.CommitMultiStore, func() error, error) {
	return nil, nil, errors.New("this build has no flat store; use -control")
}
