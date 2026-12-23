//! The Ethereum JSON-RPC of a Nibiru node.
//!
//! [`EthApi`] answers the methods from any
//! [`ChainBackend`](nibiru_node_rpc::ChainBackend).
//! [`GoNode`] does so over the BFT RPC of a Go node, so this service runs in
//! front of today's nodes and can be compared with their own Ethereum RPC.
//! Answers follow Go's `evm/jsonrpc`.

mod api;
mod debug;
mod error;
mod filters;
mod go_node;
mod params;
mod revert;
mod rlp;
mod server;
mod tx;

pub use api::{EthApi, Limits};
pub use error::Result;
pub use go_node::GoNode;
pub use server::{router, ServerLimits};
