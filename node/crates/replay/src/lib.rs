//! Repeats what a Go node did on another application and reports where they
//! differ. `export/` writes the trace, and `FORMAT.md` describes it.
//!
//! Implement [`Node`] for the application under test, open a [`Trace`], and
//! call [`replay`].

mod compare;
mod replay;
mod trace;

pub use compare::{
    Difference, Phase, GAS_WITHOUT_METER, GAS_WITHOUT_METER_THEN_CONTRACT,
    EPOCHS, GO_PANIC, GO_SOURCE, IBC_LOCALHOST_CLIENT, OUT_OF_GAS_LOCATION,
};
pub use replay::{read_all, replay, BlockPhases, Node, Options, Report};
pub use trace::{Block, Genesis, Phases, Records, Start, Trace, Write};

#[cfg(test)]
mod nibiru_test;
#[cfg(test)]
mod replay_test;
