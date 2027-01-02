use std::collections::HashSet;
use std::net::SocketAddr;

use nibiru_bft_proto::p2p::{
    DefaultNodeInfo, DefaultNodeInfoOther, ProtocolVersion,
};

use crate::{address, Error, NetAddress, NodeId};

/// Versions from `bft/version`.
pub const P2P_PROTOCOL: u64 = 8;
pub const BLOCK_PROTOCOL: u64 = 11;

pub(crate) const MAX_SIZE: usize = 10_240;
const MAX_CHANNELS: usize = 16;

/// What two nodes tell each other after the encrypted handshake.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct NodeInfo {
    pub p2p_version: u64,
    pub block_version: u64,
    pub app_version: u64,
    pub id: NodeId,
    /// Where the node says it accepts peers. Not verified.
    pub listen_addr: String,
    pub network: String,
    pub version: String,
    pub channels: Vec<u8>,
    pub moniker: String,
    pub tx_index: String,
    pub rpc_address: String,
}

impl NodeInfo {
    /// Our own info. [`crate::Switch::new`] fills in the channels.
    pub fn new(
        id: NodeId,
        network: &str,
        moniker: &str,
        listen_addr: &str,
    ) -> Self {
        Self {
            p2p_version: P2P_PROTOCOL,
            block_version: BLOCK_PROTOCOL,
            app_version: 0,
            id,
            listen_addr: listen_addr.into(),
            network: network.into(),
            version: env!("CARGO_PKG_VERSION").into(),
            channels: vec![],
            moniker: moniker.into(),
            tx_index: "off".into(),
            rpc_address: String::new(),
        }
    }

    /// Where the node says it accepts peers, if it gave an IP. A host name is
    /// not looked up.
    pub fn net_address(&self) -> Option<NetAddress> {
        let (host, port) =
            address::split_host(strip_protocol(&self.listen_addr))?;
        Some(NetAddress::new(
            self.id,
            SocketAddr::new(host.parse().ok()?, port),
        ))
    }

    pub fn to_proto(&self) -> DefaultNodeInfo {
        DefaultNodeInfo {
            protocol_version: Some(ProtocolVersion {
                p2p: self.p2p_version,
                block: self.block_version,
                app: self.app_version,
            }),
            default_node_id: self.id.to_string(),
            listen_addr: self.listen_addr.clone(),
            network: self.network.clone(),
            version: self.version.clone(),
            channels: self.channels.clone().into(),
            moniker: self.moniker.clone(),
            other: Some(DefaultNodeInfoOther {
                tx_index: self.tx_index.clone(),
                rpc_address: self.rpc_address.clone(),
            }),
        }
    }

    /// Reads and checks a peer's info against the ID its key proved.
    pub fn from_proto(p: DefaultNodeInfo, id: NodeId) -> Result<Self, Error> {
        if p.default_node_id != id.to_string() {
            return Err(Error::WrongId {
                expected: id,
                got: p.default_node_id,
            });
        }
        let version = p.protocol_version.unwrap_or_default();
        let other = p.other.unwrap_or_default();
        let info = Self {
            p2p_version: version.p2p,
            block_version: version.block,
            app_version: version.app,
            id,
            listen_addr: p.listen_addr,
            network: p.network,
            version: p.version,
            channels: p.channels.to_vec(),
            moniker: p.moniker,
            tx_index: other.tx_index,
            rpc_address: other.rpc_address,
        };
        info.validate()?;
        Ok(info)
    }

    /// The rules of Go's `Validate`, except that a host name in `listen_addr`
    /// is not looked up: a peer should not be able to make us query DNS.
    pub fn validate(&self) -> Result<(), Error> {
        let check = |ok: bool, why: &str| match ok {
            true => Ok(()),
            false => Err(Error::InvalidNodeInfo(why.into())),
        };
        let listen = address::split_host(strip_protocol(&self.listen_addr));
        check(listen.is_some(), "listen address")?;
        check(self.version.is_empty() || is_text(&self.version), "version")?;
        check(self.channels.len() <= MAX_CHANNELS, "too many channels")?;
        let unique: HashSet<_> = self.channels.iter().collect();
        check(unique.len() == self.channels.len(), "duplicate channel")?;
        check(is_text(&self.moniker), "moniker")?;
        check(matches!(&*self.tx_index, "" | "on" | "off"), "tx_index")?;
        check(
            self.rpc_address.is_empty() || is_text(&self.rpc_address),
            "RPC address",
        )
    }

    /// Two nodes can talk if they share the block version, the network and at
    /// least one channel.
    pub fn compatible_with(&self, other: &Self) -> Result<(), Error> {
        let err = |what: &str,
                   ours: &dyn std::fmt::Debug,
                   theirs: &dyn std::fmt::Debug| {
            Err(Error::Incompatible(format!(
                "{what}: ours {ours:?}, theirs {theirs:?}"
            )))
        };
        if self.block_version != other.block_version {
            return err(
                "block version",
                &self.block_version,
                &other.block_version,
            );
        }
        if self.network != other.network {
            return err("network", &self.network, &other.network);
        }
        let shared = self.channels.iter().any(|c| other.channels.contains(c));
        if !self.channels.is_empty() && !shared {
            return err("no common channel", &self.channels, &other.channels);
        }
        Ok(())
    }
}

fn strip_protocol(addr: &str) -> &str {
    addr.split_once("://").map_or(addr, |(_, rest)| rest)
}

/// Printable ASCII with something other than spaces.
fn is_text(s: &str) -> bool {
    s.bytes().all(|b| (32..=126).contains(&b)) && !s.trim_matches(' ').is_empty()
}

#[cfg(test)]
mod tests {
    use super::*;

    fn info() -> NodeInfo {
        let mut info =
            NodeInfo::new(NodeId([7; 20]), "net", "node", "tcp://0.0.0.0:26656");
        info.channels = vec![1, 2];
        info
    }

    /// Cases from `TestNodeInfoValidate`.
    #[test]
    fn validates_like_go() {
        type Change = fn(&mut NodeInfo);
        let bad: [(&str, Change); 12] = [
            ("too many channels", |i| i.channels = (0..17).collect()),
            ("duplicate channel", |i| i.channels = vec![1, 2, 1]),
            ("listen address", |i| {
                i.listen_addr = "not-an-address".into()
            }),
            ("listen port", |i| i.listen_addr = "0.0.0.0:99999".into()),
            ("version tab", |i| i.version = "1\t2".into()),
            ("version space", |i| i.version = "  ".into()),
            ("moniker empty", |i| i.moniker = "".into()),
            ("moniker spaces", |i| i.moniker = "  ".into()),
            ("moniker unicode", |i| i.moniker = "¢§µ".into()),
            ("tx index", |i| i.tx_index = "maybe".into()),
            ("rpc tab", |i| i.rpc_address = "a\tb".into()),
            ("rpc spaces", |i| i.rpc_address = " ".into()),
        ];
        for (name, change) in bad {
            let mut info = info();
            change(&mut info);
            assert!(info.validate().is_err(), "{name}");
        }
        let good: [Change; 4] = [
            |_| (),
            |i| i.channels = vec![],
            |i| i.version = "".into(),
            |i| i.listen_addr = "tcp://node.example.com:26656".into(),
        ];
        for change in good {
            let mut info = info();
            change(&mut info);
            info.validate().unwrap();
        }
    }

    /// Cases from `TestNodeInfoCompatible`.
    #[test]
    fn compares_like_go() {
        let ours = info();
        let mut theirs = info();
        theirs.channels = vec![2, 9];
        theirs.app_version = 5;
        theirs.p2p_version = 1;
        ours.compatible_with(&theirs).unwrap();
        let bad: [fn(&mut NodeInfo); 4] = [
            |i| i.block_version += 1,
            |i| i.network = "other".into(),
            |i| i.channels = vec![9],
            |i| i.channels = vec![],
        ];
        for change in bad {
            let mut theirs = info();
            change(&mut theirs);
            assert!(ours.compatible_with(&theirs).is_err());
        }
    }

    #[test]
    fn rejects_an_id_the_key_does_not_prove() {
        let info = info();
        assert_eq!(
            NodeInfo::from_proto(info.to_proto(), info.id).unwrap(),
            info
        );
        assert!(NodeInfo::from_proto(info.to_proto(), NodeId([8; 20])).is_err());
        let mut upper = info.to_proto();
        upper.default_node_id = NodeId([0xab; 20]).to_string().to_uppercase();
        assert!(NodeInfo::from_proto(upper, NodeId([0xab; 20])).is_err());
    }
}
