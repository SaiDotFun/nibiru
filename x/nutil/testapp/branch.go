package testapp

import (
	sdk "github.com/NibiruChain/nibiru/v2/lib/cosmos-sdk/types"
)

// BranchState returns a context whose writes never reach ctx, so tests can
// share an app without seeing each other's state. It has its own events, gas
// meter and EVM error, which copies of a context share.
//
// It does not cover what an app keeps in memory, or EVM precompiles, which use
// the app created last. For EVM tests, see evmtest.SharedTestDeps.
func BranchState(ctx sdk.Context) sdk.Context {
	return sdk.NewContext(ctx.MultiStore().CacheMultiStore(),
		ctx.BlockHeader(), ctx.IsCheckTx(), ctx.Logger()).
		WithChainID(ctx.ChainID())
}
