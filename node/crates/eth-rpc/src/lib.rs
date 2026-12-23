//! The Ethereum JSON-RPC of a Nibiru node.
//!
//! [`EthApi`] answers the methods from any
//! [`ChainBackend`](nibiru_node_rpc::ChainBackend).
//! Answers follow Go's `evm/jsonrpc`.

mod api;
mod debug;
mod error;
mod filters;
mod params;
mod revert;
mod rlp;
mod server;
mod subscribe;
mod tx;

pub use api::{EthApi, Limits};
pub use error::Result;
pub use server::{router, ServerLimits};
