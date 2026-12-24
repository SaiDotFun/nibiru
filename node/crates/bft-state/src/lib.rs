//! Block and state storage, block validation, and the change from one state to
//! the next, on an ABCI application. Follows `bft/store` and `bft/state`, but
//! the database has its own format.

mod client;
mod error;
mod executor;
mod genesis;
mod handshake;
mod store;
mod update;
mod validate;

use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_types::proto::abci::ResponseFinalizeBlock;
use nibiru_bft_types::{Block, BlockId, State};

pub use client::SocketClient;
pub use error::{Error, Result};
pub use executor::{tx_limits, Executor};
pub use genesis::Genesis;
pub use handshake::handshake;
pub use store::{compact_database, open_database, Store};
pub use update::{genesis_state, init_chain_state, next_state};
pub use validate::validate_block;

#[cfg(test)]
mod go_chain_test;
#[cfg(test)]
mod testnode;
#[cfg(test)]
mod testutil;

/// A block whose results and state are on disk. The executor sends one
/// `Arc<CommittedBlock>` per height to subscribers.
#[derive(Clone, Debug)]
pub struct CommittedBlock {
    pub block: Arc<Block>,
    pub id: BlockId,
    pub results: Arc<ResponseFinalizeBlock>,
}

/// How a [`CommittedBlock`] ran on this node.
#[derive(Clone, Debug)]
pub struct BlockRun {
    pub block: Arc<CommittedBlock>,
    /// The state that the block ran on, with its validators and the signers of
    /// its last commit.
    pub before: State,
    /// How long the application took for `FinalizeBlock`.
    pub finalize_time: Duration,
}
