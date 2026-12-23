//! The Wasm module of the Rust node: x/wasm's messages, records, events and
//! gas, running `cosmwasm-vm` in the same process.
//!
//! State is the whole flat key space (`escaped(store) | key`). The host reads
//! and writes the `wasm` store, creates contract accounts and moves coins. The
//! rest of the node is reached through [`Chain`].
//!
//! IBC is not supported: contracts with IBC entry points run, but get no port,
//! and IBC messages and queries fail as unknown.

mod access;
mod address;
mod dispatch;
mod error;
mod gas;
mod gojson;
mod host;
pub mod keys;
mod msg;
pub mod proto;
mod query;
mod verification;
mod vm;
mod wire;

#[cfg(test)]
mod vectors_test;

pub use address::{decode as decode_address, encode as encode_address};
pub use error::{sdk, wasm, Code, Error, Result};
pub use gas::MULTIPLIER;
pub use host::{
    Branch, Chain, Config, Ctx, RoleCaller, State, WasmHost, MAX_WASM_SIZE,
};
pub use msg::{validate_message, ValidateBasic};
pub use query::ChainQuery;
pub use wire::validate_contract_json;
