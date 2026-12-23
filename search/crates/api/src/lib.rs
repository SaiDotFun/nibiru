//! The search RPC methods of the node, answered from the search store.
//!
//! `Server` is a complete HTTP server. Another server can call `Api::call` with
//! `Args` instead, and must then limit concurrent searches itself.

mod args;
mod eth;
mod events;
mod json;
mod methods;
mod metrics;
mod node;
mod pause;
mod server;
mod slow;
mod target;

pub use args::Args;
pub use json::TxProof;
pub use methods::{Api, Failure, Method, Progress, METHODS};
pub use node::Node;
pub use server::{Limits, Server};
