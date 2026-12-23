# x-staking

Validators, delegations and unbonding for Nibiru, as a system contract. It
follows the Go x/staking module: the same share rounding, errors, events and
order of effects.

- **Storage is the Go module's.** Keys and value bytes match, so activation
  copies records unchanged and the Go keeper can still answer queries from the
  contract's store. `src/state.rs` has the key table.
- **The contract holds no coins.** The bonded and not-bonded pools stay module
  accounts. Each call returns one ordered list of effects, and the host applies
  them: bank moves, burns, native events, and hooks for distribution and
  slashing. Any failure undoes the whole call.
- **Hooks carry their inputs.** A hook includes the validator's tokens and
  shares from the moment Go would have called it.

Transactions enter through `execute`, with the delegator as sender. The host
enters through `sudo` for the end of a block, slashing, jailing and params.

```bash
cargo test -p x-staking
go test ./wasm-contracts/x-staking/parity  # the recording the Rust tests replay
```

`TestContractInVM` in the same package compares the native module with the
contract in the Wasm VM, behind the module's adapter. It needs libwasmvm 1.6.0
and a contract built with Rust 1.86 and binaryen 116, because the VM rejects the
output of newer compilers:

```bash
cargo +1.86.0 build --release --target wasm32-unknown-unknown -p x-staking --lib
wasm-opt -Os --enable-sign-ext --signext-lowering \
  target/wasm32-unknown-unknown/release/x_staking.wasm -o /tmp/x_staking.wasm
STAKING_WASM=/tmp/x_staking.wasm go test -v -run TestContractInVM \
  ./wasm-contracts/x-staking/parity
```
