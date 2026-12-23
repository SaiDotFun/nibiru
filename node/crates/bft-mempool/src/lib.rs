//! Transactions that wait for a block, in the order they arrived, and their
//! gossip on channel 0x30. Follows `bft/mempool`.
//!
//! The pool knows no block lanes or priorities. The application orders a block
//! in `PrepareProposal`.

mod gossip;
mod pool;
mod seen;

pub use gossip::{channel, gossip};
pub use pool::{Config, Pool, Rejected};

#[cfg(test)]
mod gossip_test;
#[cfg(test)]
mod pool_test;
#[cfg(test)]
mod testapp;
