//! Runs the consensus state machine on a node, among its peers.
//!
//! [`Driver`] is the consensus thread: it feeds the machine and does what the
//! machine asks. [`Reactor`] carries [`Message`]s between that thread and the
//! switch. [`PeerState`] is what we know a peer has.

mod driver;
#[cfg(test)]
mod go_test;
mod message;
mod peer_state;
mod reactor;
mod record;
#[cfg(test)]
mod test_locks;
#[cfg(test)]
mod testing;

pub use driver::*;
pub use message::*;
pub use peer_state::*;
pub use reactor::*;
