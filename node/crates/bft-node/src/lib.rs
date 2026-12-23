//! The consensus node: settings, start-up, and the parts that run together.
//!
//! So far it can only follow a chain by block sync, from genesis or from a
//! snapshot. It does not vote, take transactions or gossip consensus messages.

mod config;
mod node;
mod statesync;

pub use config::Config;
pub use node::Node;

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T> = std::result::Result<T, BoxError>;

#[cfg(test)]
mod node_test;
