use std::collections::HashSet;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::time::Duration;

use nibiru_bft_p2p::{ConnConfig, NetAddress, NodeId, SwitchConfig};
use serde::{Deserialize, Deserializer};

use crate::validator::{Consensus, Mempool, GO_BACKEND};
use crate::Result;

/// The settings that this node reads from Go's `config.toml`. It ignores the
/// others, so an existing home directory works as it is. A missing setting has
/// Go's default.
#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Config {
    /// The node's home. Relative paths below start here.
    #[serde(skip)]
    pub home: PathBuf,
    #[serde(flatten)]
    pub base: Base,
    pub p2p: P2p,
    /// Only a node without any state uses this.
    pub statesync: crate::statesync::Settings,
    pub mempool: Mempool,
    pub consensus: Consensus,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct Base {
    pub proxy_app: String,
    pub moniker: String,
    pub genesis_file: PathBuf,
    pub node_key_file: PathBuf,
    pub priv_validator_key_file: PathBuf,
    pub priv_validator_state_file: PathBuf,
    /// Listen here for a signer in another process, instead of the files.
    pub priv_validator_laddr: String,
    pub db_dir: PathBuf,
    /// What a Go node in this home keeps its databases in.
    pub db_backend: String,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct P2p {
    pub laddr: String,
    pub external_address: String,
    /// Comma-separated, like the ID lists below.
    pub persistent_peers: String,
    pub unconditional_peer_ids: String,
    pub max_num_inbound_peers: usize,
    #[serde(deserialize_with = "duration")]
    pub flush_throttle_timeout: Duration,
    pub max_packet_msg_payload_size: usize,
    pub send_rate: u64,
    pub recv_rate: u64,
    pub allow_duplicate_ip: bool,
}

impl Default for Base {
    fn default() -> Self {
        Self {
            proxy_app: "tcp://127.0.0.1:26658".into(),
            moniker: "anonymous".into(),
            genesis_file: "config/genesis.json".into(),
            node_key_file: "config/node_key.json".into(),
            priv_validator_key_file: "config/priv_validator_key.json".into(),
            priv_validator_state_file: "data/priv_validator_state.json".into(),
            priv_validator_laddr: String::new(),
            db_dir: "data".into(),
            db_backend: GO_BACKEND.into(),
        }
    }
}

impl Default for P2p {
    fn default() -> Self {
        let (switch, conn) = (SwitchConfig::default(), ConnConfig::default());
        Self {
            laddr: "tcp://0.0.0.0:26656".into(),
            external_address: String::new(),
            persistent_peers: String::new(),
            unconditional_peer_ids: String::new(),
            max_num_inbound_peers: switch.max_inbound,
            flush_throttle_timeout: conn.flush_throttle,
            max_packet_msg_payload_size: conn.max_packet_payload,
            send_rate: conn.send_rate,
            recv_rate: conn.recv_rate,
            allow_duplicate_ip: switch.allow_duplicate_ip,
        }
    }
}

/// Go writes durations like `1m30s`.
pub(crate) fn duration<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<Duration, D::Error> {
    let text = String::deserialize(deserializer)?;
    humantime::parse_duration(&text).map_err(serde::de::Error::custom)
}

impl Config {
    /// Reads `config/config.toml` in the node's home.
    pub fn load(home: &Path) -> Result<Self> {
        let path = home.join("config/config.toml");
        let text = std::fs::read_to_string(&path)
            .map_err(|e| format!("{}: {e}", path.display()))?;
        let config: Self = toml::from_str(&text)
            .map_err(|e| format!("{}: {e}", path.display()))?;
        Ok(Self {
            home: home.into(),
            ..config
        })
    }

    pub fn genesis_file(&self) -> PathBuf {
        self.home.join(&self.base.genesis_file)
    }

    pub fn node_key_file(&self) -> PathBuf {
        self.home.join(&self.base.node_key_file)
    }

    /// This node's own database. It does not read Go's.
    pub fn database(&self) -> PathBuf {
        self.home.join(&self.base.db_dir).join("bft.redb")
    }

    /// Where to accept peers, or `None` if `laddr` is empty.
    pub fn listen(&self) -> Result<Option<SocketAddr>> {
        let addr = without_protocol(&self.p2p.laddr);
        if addr.is_empty() {
            return Ok(None);
        }
        Ok(Some(
            addr.parse()
                .map_err(|e| format!("p2p.laddr {addr:?}: {e}"))?,
        ))
    }

    /// The address to give to peers.
    pub fn advertised(&self) -> &str {
        match without_protocol(&self.p2p.external_address) {
            "" => without_protocol(&self.p2p.laddr),
            external => external,
        }
    }

    /// Looks up the host names of the persistent peers, and leaves out those
    /// that it does not find.
    pub async fn switch(&self) -> Result<SwitchConfig> {
        let p2p = &self.p2p;
        let mut persistent = Vec::new();
        for addr in list(&p2p.persistent_peers) {
            match NetAddress::resolve(addr).await {
                Ok(addr) => persistent.push(addr),
                // The other peers may be enough.
                Err(err @ nibiru_bft_p2p::Error::Lookup(..)) => {
                    tracing::warn!(addr, %err, "left out a persistent peer");
                }
                Err(err) => {
                    return Err(format!("p2p.persistent_peers: {err}").into());
                }
            }
        }
        let unconditional = list(&p2p.unconditional_peer_ids)
            .map(str::parse)
            .collect::<std::result::Result<HashSet<NodeId>, _>>()
            .map_err(|e| format!("p2p.unconditional_peer_ids: {e}"))?;
        Ok(SwitchConfig {
            conn: ConnConfig {
                send_rate: p2p.send_rate,
                recv_rate: p2p.recv_rate,
                max_packet_payload: p2p.max_packet_msg_payload_size,
                flush_throttle: p2p.flush_throttle_timeout,
                ..Default::default()
            },
            max_inbound: p2p.max_num_inbound_peers,
            unconditional,
            persistent,
            allow_duplicate_ip: p2p.allow_duplicate_ip,
            ..Default::default()
        })
    }
}

fn without_protocol(addr: &str) -> &str {
    addr.split_once("://").map_or(addr, |(_, addr)| addr)
}

pub(crate) fn list(text: &str) -> impl Iterator<Item = &str> {
    text.split(',')
        .map(str::trim)
        .filter(|item| !item.is_empty())
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn reads_a_go_config_file() {
        let config: Config = toml::from_str(
            r#"
            proxy_app = "unix:///tmp/app.sock"
            moniker = "follower"
            db_backend = "goleveldb"
            [rpc]
            laddr = "tcp://127.0.0.1:26657"
            [p2p]
            laddr = "tcp://127.0.0.1:1234"
            persistent_peers = "a@127.0.0.1:1, b@127.0.0.1:2,"
            flush_throttle_timeout = "1m5s"
            pex = true
            "#,
        )
        .unwrap();
        assert_eq!(config.base.proxy_app, "unix:///tmp/app.sock");
        assert_eq!(config.base.moniker, "follower");
        assert_eq!(config.base.db_dir, Path::new("data"), "Go's default");
        assert_eq!(config.p2p.flush_throttle_timeout, Duration::from_secs(65));
        assert_eq!(config.p2p.send_rate, 5_120_000);
        assert_eq!(config.listen().unwrap().unwrap().port(), 1234);
        assert_eq!(config.advertised(), "127.0.0.1:1234");
        assert_eq!(list(&config.p2p.persistent_peers).count(), 2);
    }

    #[tokio::test]
    async fn names_the_setting_with_a_bad_peer() {
        let mut config = Config::default();
        config.p2p.persistent_peers = "wrong".into();
        let reason = config.switch().await.err().unwrap().to_string();
        assert!(reason.starts_with("p2p.persistent_peers: "), "{reason}");
    }

    #[test]
    fn listening_is_optional_but_must_parse() {
        let mut config = Config::default();
        config.p2p.laddr = String::new();
        assert_eq!(config.listen().unwrap(), None);
        config.p2p.laddr = "tcp://nowhere".into();
        assert!(config.listen().is_err());
    }
}
