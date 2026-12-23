//! Validator liveness, jailing, tombstones and double-sign evidence.
//!
//! The host delivers each block's votes and evidence in one
//! [`msg::SudoMsg::BeginBlock`]. Penalties go to the x/staking contract as
//! submessages. See the README for the storage layout.

pub mod contract;
pub mod error;
mod evidence;
mod liveness;
pub mod msg;
pub mod staking;
pub mod state;

#[cfg(test)]
mod staking_test;
#[cfg(test)]
mod tests;
