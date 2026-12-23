//! Block sync: fetches blocks from peers, as `bft/blocksync` does in Go.
//!
//! [`Scheduler`] decides which block to ask of which peer. It has no clock,
//! threads or messages: the caller passes the time, and carries out the
//! [`Action`]s that each call returns.

mod pace;
mod scheduler;

pub use scheduler::*;

#[cfg(test)]
mod random;
#[cfg(test)]
mod scheduler_test;
