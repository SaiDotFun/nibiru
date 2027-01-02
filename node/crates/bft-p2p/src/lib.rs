//! Peer connections, wire compatible with `bft/p2p`.
//!
//! A [`Switch`] accepts and dials peers, checks who they are, and queues each
//! message for the reactor that registered its channel. Each peer has one
//! multiplexed connection ([`conn`]) over an encrypted stream from
//! `nibiru-bft-crypto`.
//!
//! ```no_run
//! # use nibiru_bft_p2p::*;
//! # async fn run(key: nibiru_bft_crypto::PrivateKey, info: NodeInfo) -> Result<(), Error> {
//! let mut builder = SwitchBuilder::new(SwitchConfig::default(), key, info);
//! let mut events = builder.register(&[ChannelDescriptor::new(0x20, 6)], 1000)?;
//! let (switch, _) = builder.start(Some(([0, 0, 0, 0], 26656).into())).await?;
//! while let Some(event) = events.recv().await {
//!     match event {
//!         PeerEvent::Up(peer) => drop(peer.try_send(0x20, "hello".into())),
//!         PeerEvent::Message { channel, bytes, .. } => switch.broadcast(channel, bytes),
//!         PeerEvent::Down { .. } => {}
//!     }
//! }
//! # Ok(())
//! # }
//! ```

mod address;
pub mod conn;
mod error;
mod flow;
mod node_info;
mod peer;
mod reactor;
mod switch;

pub use address::{NetAddress, NodeId};
pub use conn::{ChannelDescriptor, ConnConfig};
pub use error::{BoxError, Error};
pub use flow::FlowStatus;
pub use node_info::{NodeInfo, BLOCK_PROTOCOL, P2P_PROTOCOL};
pub use peer::Peer;
pub use reactor::{AddressBook, PeerEvent};
pub use switch::{PeerCounts, Switch, SwitchBuilder, SwitchConfig};

#[cfg(test)]
mod go_peer_test;
