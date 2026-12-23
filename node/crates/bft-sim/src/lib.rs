//! Simulation of the consensus engine: many nodes under one seeded clock and
//! one faulty network. The seed fixes every delay, loss and crash, so a
//! failing run replays exactly:
//!
//! ```text
//! cargo run --release -p nibiru-bft-sim -- 0 10000    # seeds 0 to 9999
//! cargo run --release -p nibiru-bft-sim -- 1234       # one seed, with its trace
//! cargo run --release -p nibiru-bft-sim -- shrink 1234    # only the faults it needs
//! ```

mod chain;
mod disk;
pub mod net;
pub mod rng;
mod scenario;
mod schedule;
mod shrink;
mod sim;

pub use scenario::{Fault, Scenario};
pub use shrink::shrink;
pub use sim::{run, Failure, Kind, Report, Seen, SITUATIONS};

#[cfg(test)]
mod localnet_test;
#[cfg(test)]
mod sim_test;
