package evmtest

import (
	"sync"

	"github.com/NibiruChain/nibiru/v2/evm"
	"github.com/NibiruChain/nibiru/v2/evm/precompile"
	"github.com/NibiruChain/nibiru/v2/x/nutil/testapp"
)

// sharedDeps is one chain at genesis for each test binary. Creating a chain
// wires every module and compiles the x-consensus contract.
var sharedDeps = sync.OnceValue(func() TestDeps {
	deps := NewTestDeps()
	deps.RequireShareable()
	return deps
})

// SharedTestDeps is NewTestDeps on the shared chain. Each call has a new
// sender, a default EVM genesis and its own branch of the genesis state.
//
// Use NewTestDeps in a test that commits a block (DeployAndExecuteERC20Transfer
// does), begins one, or changes the app outside its stores: ApplyUpgrade,
// SetUpgradeHandler, BindWasm and ConfigureEthCallQueries do. A chain without
// x-consensus also needs its own app, because the consensus keeper remembers
// the contract address in memory.
func SharedTestDeps() TestDeps {
	deps := sharedDeps().Branch()
	deps.GenState = evm.DefaultGenesisState()
	deps.Sender = NewEthPrivAcc()
	return deps
}

// Branch returns deps on its own branch of the state. It also points the EVM's
// precompiles, which are global to the process, back at this app, since every
// new app replaces them. Only the app used last can call them.
func (deps TestDeps) Branch() TestDeps {
	deps.RequireShareable()
	precompile.InitPrecompiles(deps.App.PublicKeepers)
	deps.SetCtx(testapp.BranchState(deps.Ctx()))
	return deps
}

// RequireShareable panics if deps has an open StateDB. Copies of deps would
// share it, and SetCtx would write through it.
func (deps TestDeps) RequireShareable() {
	if deps.IsActiveStateTransition() {
		panic("shared TestDeps has an open StateDB")
	}
}
