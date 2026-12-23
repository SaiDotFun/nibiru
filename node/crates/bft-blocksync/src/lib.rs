//! Block sync: fetches blocks from peers, checks and applies them, as
//! `bft/blocksync` does in Go. Speaks the same messages on the same channel.
//!
//! [`follow`] runs a node that has no consensus of its own. [`catch_up`] ends at
//! the tip, where consensus takes over. [`Scheduler`] decides which block to ask of which peer. It has no clock, threads or
//! messages: the caller passes the time, and carries out the [`Action`]s that
//! each call returns.

mod ahead;
mod follow;
mod message;
mod pace;
mod scheduler;

pub use follow::{catch_up, follow, Synced};
pub use message::CHANNEL;
pub use scheduler::*;

#[cfg(test)]
mod follow_test;
#[cfg(test)]
mod go_peer_test;
#[cfg(test)]
mod random;
#[cfg(test)]
mod scheduler_test;
