//! The consensus state machine of `bft/consensus/state.go` with no clock,
//! disk or network. Each call takes one [`Input`] and the current time and
//! returns the [`Action`]s for the driver:
//!
//! ```ignore
//! let mut machine = Machine::new(config, chain_state, last_commit, my_address, now)?;
//! let actions: Vec<Action> = machine.step(now, Input::Start)?;
//! let round_state: &RoundState = machine.round_state();
//! ```

mod api;
mod machine;
#[cfg(test)]
mod replay_test;
#[cfg(test)]
mod testing;
#[cfg(test)]
mod trace_test;
mod vote_set;

pub use api::*;
pub use machine::{FullBlock, Machine, RoundState};
pub use vote_set::{HeightVoteSet, RoundVotes, VoteError, VoteSet};
