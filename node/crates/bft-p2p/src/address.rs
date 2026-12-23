use std::fmt;
use std::net::{IpAddr, Ipv4Addr, SocketAddr};
use std::str::FromStr;

use nibiru_bft_crypto::PublicKey;
use nibiru_bft_proto::p2p::NetAddress as ProtoAddress;
use serde::{Deserialize, Serialize};

use crate::Error;

/// The address of a node's public key, written as 40 lowercase hex digits.
#[derive(
    Clone, Copy, PartialEq, Eq, Hash, PartialOrd, Ord, Serialize, Deserialize,
)]
#[serde(into = "String", try_from = "String")]
pub struct NodeId(pub [u8; 20]);

impl From<PublicKey> for NodeId {
    fn from(key: PublicKey) -> Self {
        Self(key.address())
    }
}

impl From<NodeId> for String {
    fn from(id: NodeId) -> Self {
        id.to_string()
    }
}

impl TryFrom<String> for NodeId {
    type Error = Error;

    fn try_from(s: String) -> Result<Self, Error> {
        s.parse()
    }
}

impl fmt::Display for NodeId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        self.0.iter().try_for_each(|b| write!(f, "{b:02x}"))
    }
}

impl fmt::Debug for NodeId {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        fmt::Display::fmt(self, f)
    }
}

impl FromStr for NodeId {
    type Err = Error;

    fn from_str(s: &str) -> Result<Self, Error> {
        let bad = || {
            Error::InvalidAddress(
                s.into(),
                "node ID must be 40 hex digits".into(),
            )
        };
        if s.len() != 40 || !s.bytes().all(|b| b.is_ascii_hexdigit()) {
            return Err(bad());
        }
        let mut id = [0; 20];
        for (i, byte) in id.iter_mut().enumerate() {
            *byte = u8::from_str_radix(&s[2 * i..2 * i + 2], 16)
                .map_err(|_| bad())?;
        }
        Ok(Self(id))
    }
}

/// Where to reach a node: `id@ip:port`.
#[derive(Clone, Copy, Debug, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct NetAddress {
    pub id: NodeId,
    pub ip: IpAddr,
    pub port: u16,
}

impl NetAddress {
    /// An IPv4 address mapped into IPv6 becomes plain IPv4, as in Go.
    pub fn new(id: NodeId, addr: SocketAddr) -> Self {
        Self {
            id,
            ip: addr.ip().to_canonical(),
            port: addr.port(),
        }
    }

    pub fn socket_addr(&self) -> SocketAddr {
        SocketAddr::new(self.ip, self.port)
    }

    /// Parses `id@host:port`, with an optional `tcp://` in front, and looks the
    /// host up if it is a name.
    pub async fn resolve(s: &str) -> Result<Self, Error> {
        let (id, host, port) = split(s)?;
        if let Ok(ip) = host.parse::<IpAddr>() {
            return Ok(Self::new(id, SocketAddr::new(ip, port)));
        }
        let mut found = tokio::net::lookup_host((host, port))
            .await
            .map_err(|e| Error::Lookup(host.into(), e))?;
        let addr = found.next().ok_or_else(|| {
            Error::Lookup(host.into(), std::io::ErrorKind::NotFound.into())
        })?;
        Ok(Self::new(id, addr))
    }

    pub fn to_proto(&self) -> ProtoAddress {
        ProtoAddress {
            id: self.id.to_string(),
            ip: self.ip.to_string(),
            port: self.port.into(),
        }
    }

    pub fn from_proto(p: &ProtoAddress) -> Result<Self, Error> {
        let bad = |why: &str| {
            Error::InvalidAddress(
                format!("{}@{}:{}", p.id, p.ip, p.port),
                why.into(),
            )
        };
        let ip: IpAddr = p.ip.parse().map_err(|_| bad("invalid IP"))?;
        let port = p.port.try_into().map_err(|_| bad("invalid port"))?;
        Ok(Self::new(p.id.parse()?, SocketAddr::new(ip, port)))
    }

    /// Whether the IP can be dialed at all.
    pub fn valid(&self) -> bool {
        !self.ip.is_unspecified()
            && self.ip != IpAddr::V4(Ipv4Addr::BROADCAST)
            && !self.in_v6([0x2001, 0x0db8], 32)
    }

    pub fn local(&self) -> bool {
        match self.ip {
            IpAddr::V4(ip) => ip.is_loopback() || ip.octets()[0] == 0,
            IpAddr::V6(ip) => ip.is_loopback(),
        }
    }

    /// Whether the address is reachable from the public internet, by the same
    /// ranges as Go's `Routable`.
    pub fn routable(&self) -> bool {
        let private = match self.ip {
            IpAddr::V4(ip) => ip.is_private() || ip.is_link_local(),
            IpAddr::V6(_) => {
                self.in_v6([0xfe80, 0], 64)
                    || self.in_v6([0xfc00, 0], 7)
                    || self.in_v6([0x2001, 0x0010], 28)
            }
        };
        self.valid() && !private && !self.local()
    }

    /// Whether an IPv6 address starts with the first `bits` of `prefix`; the
    /// groups after the first two are zero.
    fn in_v6(&self, prefix: [u16; 2], bits: u32) -> bool {
        let IpAddr::V6(ip) = self.ip else {
            return false;
        };
        let prefix =
            (u128::from(prefix[0]) << 112) | (u128::from(prefix[1]) << 96);
        (ip.to_bits() ^ prefix) >> (128 - bits) == 0
    }
}

impl fmt::Display for NetAddress {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}@{}", self.id, self.socket_addr())
    }
}

/// Splits `[proto://]id@host:port` without looking the host up.
pub(crate) fn split(s: &str) -> Result<(NodeId, &str, u16), Error> {
    let bad = |why: &str| Error::InvalidAddress(s.into(), why.into());
    let rest = s.split_once("://").map_or(s, |(_, rest)| rest);
    let (id, host_port) =
        rest.split_once('@').ok_or_else(|| bad("no node ID"))?;
    let (host, port) =
        split_host(host_port).ok_or_else(|| bad("expected host:port"))?;
    Ok((id.parse()?, host, port))
}

/// Splits `host:port` or `[ipv6]:port`.
pub(crate) fn split_host(s: &str) -> Option<(&str, u16)> {
    let (host, port) = s.rsplit_once(':')?;
    let host = match host.strip_prefix('[') {
        Some(host) => host.strip_suffix(']')?,
        None if host.contains(':') => return None,
        None => host,
    };
    let digits = !port.is_empty() && port.bytes().all(|b| b.is_ascii_digit());
    if host.is_empty() || host.contains(['@', '/', '[', ']']) || !digits {
        return None;
    }
    Some((host, port.parse().ok()?))
}

#[cfg(test)]
mod tests {
    use super::*;

    const ID: &str = "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef";

    /// Cases from `TestNewNetAddressString`.
    #[tokio::test]
    async fn parses_addresses_like_go() {
        for (input, want) in [
            (
                format!("{ID}@127.0.0.1:8080"),
                format!("{ID}@127.0.0.1:8080"),
            ),
            (
                format!("tcp://{ID}@127.0.0.1:8080"),
                format!("{ID}@127.0.0.1:8080"),
            ),
            (
                format!("udp://{ID}@127.0.0.1:8080"),
                format!("{ID}@127.0.0.1:8080"),
            ),
            (format!("{ID}@[::1]:80"), format!("{ID}@[::1]:80")),
            (
                format!("{ID}@[::ffff:1.2.3.4]:80"),
                format!("{ID}@1.2.3.4:80"),
            ),
        ] {
            assert_eq!(
                NetAddress::resolve(&input).await.unwrap().to_string(),
                want
            );
        }
        for input in [
            "127.0.0.1:8080",
            "tcp//deadbeef@127.0.0.1:8080",
            "deadbeef@127.0.0.1:8080",
            "",
            "tcp://@127.0.0.1:8080",
            "@",
            " @",
            "tcp://deadbeef@127.0.0.1:8080",
            &format!("{ID}@127.0.0:8080x"),
            &format!("{ID}@:26656"),
            &format!("{ID}@1.2.3.4"),
            &format!("{ID}@::1:80"),
            &format!("{ID}@1.2.3.4:65536"),
            &format!("{ID}@a@1.2.3.4:1"),
            "xxxxbeefdeadbeefdeadbeefdeadbeefdeadbeef@127.0.0.1:8080",
        ] {
            assert!(NetAddress::resolve(input).await.is_err(), "{input}");
        }
    }
}
