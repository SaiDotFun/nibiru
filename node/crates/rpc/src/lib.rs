//! The consensus RPC of the node: the methods and JSON of `bft/rpc`.
//!
//! [`ChainBackend`] is what a server needs from a node. The Ethereum, gRPC and
//! REST servers use it too. [`jsonrpc`] reads and writes JSON-RPC 2.0 messages
//! and knows nothing about the methods.

mod backend;
pub mod jsonrpc;

pub use backend::*;
