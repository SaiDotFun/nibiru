//! The consensus RPC of the node: the methods and JSON of `bft/rpc`.
//!
//! [`ChainBackend`] is what a server needs from a node. The Ethereum, gRPC and
//! REST servers use it too. [`jsonrpc`] reads and writes JSON-RPC 2.0 messages
//! and knows nothing about the methods.

mod args;
mod backend;
mod blocks;
mod go_node;
pub mod json;
pub mod jsonrpc;
mod methods;
mod results;
mod server;
pub mod transport;

pub use backend::*;
pub use args::Args;
pub use go_node::GoNode;
pub use methods::{Failure, Search};
pub use server::{Config, Server};
