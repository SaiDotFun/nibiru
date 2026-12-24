//! The consensus node: settings, start-up, and the parts that run together.
//!
//! By default it follows a chain by block sync, and passes transactions on. It
//! does not vote or gossip consensus messages. See [`Role`].
//!
//! For a backup, stop the node and the application, and copy the databases of
//! both together.

mod compact;
mod config;
mod metrics;
mod node;
mod rounds;
mod statesync;
mod validator;

pub use compact::compact;
pub use config::Config;
pub use node::{Node, Role};

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;
pub type Result<T> = std::result::Result<T, BoxError>;

#[cfg(test)]
mod mainnet_test;
#[cfg(test)]
mod nibid_test;
#[cfg(test)]
mod node_test;
#[cfg(test)]
mod peers_test;
#[cfg(test)]
mod test_locks;
#[cfg(test)]
mod validator_test;
