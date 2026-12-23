//! ABCI 2.0 for the Rust node: the message types from `bft/`, the
//! [`Application`] trait, and the socket server that consensus connects to.

mod app;
mod server;

#[allow(clippy::all)]
pub mod proto {
    include!(concat!(env!("OUT_DIR"), "/proto.rs"));
}

pub use app::Application;
pub use proto::tendermint::{abci, crypto, types, version};
pub use server::Server;
