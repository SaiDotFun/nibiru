use std::io;
use std::net::IpAddr;

use crate::NodeId;

pub type BoxError = Box<dyn std::error::Error + Send + Sync>;

#[derive(Debug, thiserror::Error)]
pub enum Error {
    #[error("peer closed the connection")]
    Closed,
    #[error("connection: {0}")]
    Io(io::Error),
    #[error("{0} timed out")]
    Timeout(&'static str),
    /// The peer broke the rules of the multiplexed connection.
    #[error("protocol: {0}")]
    Protocol(String),
    #[error("expected node {expected}, got {got}")]
    WrongId { expected: NodeId, got: String },
    #[error("invalid node info: {0}")]
    InvalidNodeInfo(String),
    #[error("incompatible peer: {0}")]
    Incompatible(String),
    #[error("connected to ourselves")]
    ConnectedToSelf,
    #[error("already connected to or dialing {0}")]
    AlreadyConnected(NodeId),
    #[error("already connected to a peer at {0}")]
    DuplicateIp(IpAddr),
    #[error("too many inbound peers")]
    TooManyPeers,
    #[error("invalid address {0}: {1}")]
    InvalidAddress(String, String),
    #[error("could not resolve {0}: {1}")]
    Lookup(String, io::Error),
    /// A reactor blamed the peer.
    #[error("{0}")]
    Reactor(BoxError),
    #[error("the switch has stopped")]
    Stopped,
    #[error("invalid setup: {0}")]
    Setup(String),
}

impl From<io::Error> for Error {
    fn from(err: io::Error) -> Self {
        match err.kind() {
            io::ErrorKind::UnexpectedEof => Self::Closed,
            _ => Self::Io(err),
        }
    }
}
