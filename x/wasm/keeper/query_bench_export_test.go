package keeper

// DecorateBenchQueries installs benchmark-only comparison handlers on a test keeper.
func (k *Keeper) DecorateBenchQueries(decorate func(WasmVMQueryHandler) WasmVMQueryHandler) {
	k.wasmVMQueryHandler = decorate(k.wasmVMQueryHandler)
}
