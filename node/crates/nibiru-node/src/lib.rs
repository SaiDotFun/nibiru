//! The assembled Rust node: accounts, bank transfers and Wasm contracts behind
//! ABCI 2.0, on the durable flat store.
//!
//! [`NodeApp`] is the application. Consensus drives it through
//! [`Application`](nibiru_node_abci::Application), in process or over a socket.
//! Servers read it through [`NodeApp::state_at`], [`NodeApp::grpc`] and
//! [`NodeApp::simulate`], which run beside block execution and never wait for
//! it. [`LocalChain`] makes blocks for one process without a consensus engine.

mod app;
mod block;
mod consensus;
mod contract_query;
mod custom_query;
mod effects;
mod error;
mod evm;
mod evm_call;
mod evm_messages;
mod evm_proposal;
mod evm_query;
mod genesis;
mod genesis_contracts;
mod genesis_evm;
mod genesis_wasm;
mod gov;
mod grants;
mod hooks;
mod localnet;
mod messages;
mod messages_gov;
mod messages_native;
mod messages_params;
mod messages_sudo;
mod messages_tokenfactory;
mod messages_upgrade;
mod messages_validator;
mod mint;
mod modules;
mod proposal;
mod queries;
mod queries_gov;
mod queries_staking;
mod queries_wasm;
mod query;
mod snapshots;
mod steps;
mod sudo;
mod tx;

pub use app::{Config, NodeApp, STORES};
pub use block::header;
pub use error::{Error, Result};
pub use evm::UNPORTED_PRECOMPILES;
pub use localnet::LocalChain;
pub use query::QueryState;
pub use tx::TxResult;

#[cfg(test)]
mod node_test;

#[cfg(test)]
mod go_block_test;

#[cfg(test)]
mod messages_sudo_test;

#[cfg(test)]
mod messages_test;

#[cfg(test)]
mod queries_test;
