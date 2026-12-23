//! Evidence that validators broke the rules: its checks, the pool that keeps
//! it until a block has it, and its gossip. Follows `bft/evidence`, but the
//! database has its own format.

mod gossip;
mod pool;
mod verify;

pub use gossip::{gossip, CHANNEL};
pub use pool::Pool;

#[cfg(test)]
mod testutil;
