//! Checks headers without running the chain, as `bft/light` does in Go.
//!
//! A [`Client`] starts from one header hash that the operator trusts. It
//! accepts a later header if enough of the validators it trusts signed it, and
//! looks at headers in between if too few did. Then it compares the header
//! with other nodes. Calls block, so run them outside the async runtime.

mod client;
mod provider;
mod rpc;
mod state;
mod verify;

pub use client::{Client, Error, Options, Trust};
pub use provider::{Provider, ProviderError};
pub use rpc::RpcProvider;
pub use state::TrustedStates;
pub use verify::{verify, VerifyError, DEFAULT_TRUST_LEVEL};
