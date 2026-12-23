use std::sync::Arc;

use bytes::Bytes;

use crate::{NetAddress, NodeId, Peer};

/// What a reactor hears from the switch, on the queue it got from
/// [`crate::SwitchBuilder::register`].
///
/// For each connection there is one `Up`, then its messages in order, then one
/// `Down`. A node that connects again only does so after its `Down`. When the
/// switch stops, the queue closes and the remaining `Down`s are not sent.
#[derive(Clone)]
pub enum PeerEvent {
    /// The peer is connected. Work done for it should end on [`Peer::closed`].
    Up(Arc<Peer>),
    /// One message, still protobuf encoded. Reactors decode and check it, and
    /// call [`Peer::stop_for_error`] if it is bad.
    Message {
        peer: Arc<Peer>,
        channel: u8,
        bytes: Bytes,
    },
    /// The connection ended. `reason` is `None` if this node chose to end it
    /// without blaming the peer.
    Down {
        peer: Arc<Peer>,
        reason: Option<String>,
    },
}

/// What the switch tells the address book of the peer exchange.
pub trait AddressBook: Send + Sync + 'static {
    /// Peers named in the node's settings. Save them right away.
    fn add_configured(&self, peers: &[NetAddress]);
    fn mark_good(&self, id: &NodeId);
}
