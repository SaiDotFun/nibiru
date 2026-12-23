package upgrades_test

import (
	"sync"

	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"

	"github.com/NibiruChain/nibiru/v2/evm/evmtest"
)

// genesisDeps is one chain at genesis for the whole package. Creating a chain
// wires every module and compiles the x-consensus contract.
var genesisDeps = sync.OnceValue(func() evmtest.TestDeps {
	deps := evmtest.NewTestDeps()
	requireShareable(deps)
	return deps
})

// requireShareable panics if deps has an open StateDB. Copies of deps would
// share it, and SetCtx would write through it instead of branching the state.
func requireShareable(deps evmtest.TestDeps) {
	if deps.IsActiveStateTransition() {
		panic("shared test fixture has an open StateDB")
	}
}

// newTestDeps returns the shared chain on its own branch of the genesis state.
//
// Call evmtest.NewTestDeps instead in a test that commits a block, begins one,
// or changes the app outside its stores: ApplyUpgrade, SetUpgradeHandler and
// BindWasm do. A chain without x-consensus also needs its own app, because the
// consensus keeper remembers the contract address in memory.
func newTestDeps() evmtest.TestDeps {
	deps := genesisDeps()
	deps.SetCtx(branchState(deps.Ctx()))
	return deps
}

// branchState returns a context whose writes never reach ctx. It has its own
// events, gas meter and EVM error, which copies of a context share.
func branchState(ctx sdk.Context) sdk.Context {
	return sdk.NewContext(ctx.MultiStore().CacheMultiStore(),
		ctx.BlockHeader(), ctx.IsCheckTx(), ctx.Logger()).
		WithChainID(ctx.ChainID())
}
