package keeper_test

import (
	"sync"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/app"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// genesisApp is one app at genesis for the whole package. Creating an app
// wires every module and compiles the x-consensus contract.
var genesisApp = sync.OnceValues(testapp.NewNibiruTestAppAndContext)

// setup returns the shared app and a context on its own branch of the genesis
// state, which is never written back. A test that commits blocks needs its own
// app.
func setup() (*app.NibiruApp, sdk.Context) {
	nibiru, genesis := genesisApp()
	return nibiru, testapp.BranchState(genesis)
}
