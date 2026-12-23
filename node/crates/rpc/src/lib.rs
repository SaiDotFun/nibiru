//! The consensus RPC of the node: the methods and JSON of `bft/rpc`.
//!
//! [`ChainBackend`] is what a server needs from a node. The Ethereum, gRPC and
//! REST servers use it too. [`jsonrpc`] reads and writes JSON-RPC 2.0 messages
//! and knows nothing about the methods.

mod args;
mod backend;
mod blocks;
mod events;
mod filter;
mod go_node;
pub mod json;
pub mod jsonrpc;
mod methods;
mod native;
#[cfg(test)]
mod node_test;
mod peers;
mod query;
mod results;
mod server;
pub mod transport;
mod ws;

pub use args::Args;
pub use backend::*;
pub use go_node::GoNode;
pub use methods::{tx_hash, Failure, Search};
pub use native::{NativeNode, Parts, TxIndex};
pub use server::{Config, Server};
