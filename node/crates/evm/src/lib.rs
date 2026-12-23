//! The EVM of the Rust node: revm on Nibiru's account, code, slot and balance
//! layout, with the execution rules of the Go node's `evm` module.

mod abi;
mod address;
mod ethereum_tx;
mod exec;
mod failure;
mod funtoken;
mod funtoken_msgs;
mod hook;
mod journal;
pub mod layout;
mod method;
mod oracle;
pub mod precompile;
mod step_cost;
mod text;
mod toll;
mod trace;
mod wasm;

pub use ethereum_tx::*;
pub use exec::{
    intrinsic_gas, transact, transact_until, BlockConfig, Evm, Message,
    MessageError, Receipt, TxOutcome,
};
pub use funtoken::FunToken;
pub use funtoken_msgs::*;
pub use journal::{Sdb, EVM_MODULE, EVM_READONLY};
pub use oracle::OraclePrecompile;
pub use precompile::{Precompile, PrecompileCall, PrecompileOutput};
pub use text::to_bytes as text_bytes;
pub use trace::{trace, StepOptions, Trace, TraceError};
pub use wasm::{
    Instantiate, WasmContracts, WasmError, WasmPrecompile, WasmState,
};

#[cfg(test)]
mod ethereum_tx_test;
#[cfg(test)]
mod funtoken_msgs_test;
#[cfg(test)]
mod hook_test;
#[cfg(test)]
mod trace_test;
#[cfg(test)]
mod vectors_test;
