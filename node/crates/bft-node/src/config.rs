use std::collections::HashSet;
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::time::Duration;

use nibiru_bft_p2p::{ConnConfig, NetAddress, NodeId, SwitchConfig};
use nibiru_bft_pex::{AddrBook, PexConfig};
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
    pub instrumentation: crate::metrics::Settings,
    pub storage: Storage,
}

#[derive(Clone, Debug, Default, Deserialize)]
#[serde(default)]
pub struct Storage {
    /// Keep the results of the last block only, which saves disk space. RPC
    /// methods like `block_results` need the others.
    pub discard_abci_responses: bool,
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
    /// One level, or a list such as `state:debug,p2p:error,*:info`.
    pub log_level: String,
    /// `plain` or `json`.
    pub log_format: String,
}

#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct P2p {
    pub laddr: String,
    pub external_address: String,
    /// Comma-separated, like the ID lists below.
    pub persistent_peers: String,
    pub unconditional_peer_ids: String,
    /// Peers whose addresses this node does not give to others.
    pub private_peer_ids: String,
    pub max_num_inbound_peers: usize,
    /// Peers to dial, not counting unconditional ones.
    pub max_num_outbound_peers: usize,
    /// Trade addresses with peers, and dial new ones. Without it, the node
    /// dials only its persistent peers, and the next four settings do nothing.
    pub pex: bool,
    /// Asked for addresses when the address book has nobody to dial.
    pub seeds: String,
    /// Go through the network for addresses, and hang up on each peer that
    /// has got some.
    pub seed_mode: bool,
    pub addr_book_file: PathBuf,
    /// Keep only addresses that can be reached from the internet.
    pub addr_book_strict: bool,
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
            log_level: "info".into(),
            log_format: "json".into(),
        }
    }
}

impl Default for P2p {
    fn default() -> Self {
        let (switch, conn) = (SwitchConfig::default(), ConnConfig::default());
        let pex = PexConfig::default();
        Self {
            laddr: "tcp://0.0.0.0:26656".into(),
            external_address: String::new(),
            persistent_peers: String::new(),
            unconditional_peer_ids: String::new(),
            private_peer_ids: String::new(),
            max_num_inbound_peers: switch.max_inbound,
            max_num_outbound_peers: pex.max_outbound,
            pex: true,
            seeds: String::new(),
            seed_mode: pex.seed_mode,
            addr_book_file: "config/addrbook.json".into(),
            addr_book_strict: true,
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

    pub async fn switch(&self) -> Result<SwitchConfig> {
        let p2p = &self.p2p;
        Ok(SwitchConfig {
            conn: ConnConfig {
                send_rate: p2p.send_rate,
                recv_rate: p2p.recv_rate,
                max_packet_payload: p2p.max_packet_msg_payload_size,
                flush_throttle: p2p.flush_throttle_timeout,
                ..Default::default()
            },
            max_inbound: p2p.max_num_inbound_peers,
            unconditional: ids(
                "unconditional_peer_ids",
                &p2p.unconditional_peer_ids,
            )?,
            persistent: resolve("persistent_peers", &p2p.persistent_peers)
                .await?,
            allow_duplicate_ip: p2p.allow_duplicate_ip,
            ..Default::default()
        })
    }

    /// The address book of the node `our_id`, and how to use it. `None` if
    /// `pex` is off.
    pub async fn pex(
        &self,
        our_id: NodeId,
    ) -> Result<Option<(AddrBook, PexConfig)>> {
        let p2p = &self.p2p;
        if !p2p.pex {
            return Ok(None);
        }
        let path = self.home.join(&p2p.addr_book_file);
        let private = ids("private_peer_ids", &p2p.private_peer_ids)?;
        let book =
            AddrBook::open(path.clone(), p2p.addr_book_strict, our_id, private)
                .map_err(|e| format!("{}: {e}", path.display()))?;
        let config = PexConfig {
            seeds: resolve("seeds", &p2p.seeds).await?,
            seed_mode: p2p.seed_mode,
            max_outbound: p2p.max_num_outbound_peers,
            ..Default::default()
        };
        Ok(Some((book, config)))
    }
}

/// Looks up the host names, and leaves out peers whose name it does not find.
/// An error names the `[p2p]` setting.
async fn resolve(setting: &str, peers: &str) -> Result<Vec<NetAddress>> {
    let mut found = Vec::new();
    for addr in list(peers) {
        match NetAddress::resolve(addr).await {
            Ok(addr) => found.push(addr),
            // The other peers may be enough.
            Err(err @ nibiru_bft_p2p::Error::Lookup(..)) => {
                tracing::warn!(setting, addr, %err, "left out a peer");
            }
            Err(err) => return Err(format!("p2p.{setting}: {err}").into()),
        }
    }
    Ok(found)
}

fn ids(setting: &str, text: &str) -> Result<HashSet<NodeId>> {
    list(text)
        .map(str::parse)
        .collect::<std::result::Result<_, _>>()
        .map_err(|err| format!("p2p.{setting}: {err}").into())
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
            pex = false
            seeds = "c@127.0.0.1:3"
            seed_mode = true
            addr_book_file = "book.json"
            addr_book_strict = false
            max_num_outbound_peers = 7
            [instrumentation]
            prometheus = true
            prometheus_listen_addr = "127.0.0.1:4"
            max_open_connections = 5
            namespace = "nibiru"
            [storage]
            discard_abci_responses = true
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
        assert!(!config.p2p.pex && config.p2p.seed_mode);
        assert_eq!(config.p2p.seeds, "c@127.0.0.1:3");
        assert_eq!(config.p2p.addr_book_file, Path::new("book.json"));
        assert!(!config.p2p.addr_book_strict);
        assert_eq!(config.p2p.max_num_outbound_peers, 7);
        assert!(config.storage.discard_abci_responses);
        let metrics = config.instrumentation;
        assert!(metrics.prometheus);
        assert_eq!(metrics.prometheus_listen_addr, "127.0.0.1:4");
        assert_eq!(metrics.max_open_connections, 5);
        assert_eq!(metrics.namespace, "nibiru");
    }

    #[test]
    fn serves_no_metrics_by_default_like_go() {
        let metrics = Config::default().instrumentation;
        assert!(!metrics.prometheus);
        assert_eq!(metrics.prometheus_listen_addr, ":26660");
        assert_eq!(metrics.max_open_connections, 3);
        assert_eq!(metrics.namespace, "cometbft");
    }

    #[test]
    fn finds_peers_by_default_like_go() {
        let p2p = Config::default().p2p;
        assert!(p2p.pex && p2p.addr_book_strict && !p2p.seed_mode);
        assert_eq!(p2p.addr_book_file, Path::new("config/addrbook.json"));
        assert_eq!(p2p.max_num_outbound_peers, 10);
    }

    #[tokio::test]
    async fn names_the_setting_with_a_bad_peer() {
        for setting in [
            "persistent_peers",
            "unconditional_peer_ids",
            "seeds",
            "private_peer_ids",
        ] {
            let text = format!("[p2p]\n{setting} = \"wrong\"");
            let mut config: Config = toml::from_str(&text).unwrap();
            let home = tempfile::tempdir().unwrap();
            config.home = home.path().into();
            let our_id = "00".repeat(20).parse().unwrap();
            let switch = config.switch().await.err();
            let err = match switch {
                Some(err) => err,
                None => config.pex(our_id).await.err().expect(setting),
            };
            let reason = err.to_string();
            let start = format!("p2p.{setting}: ");
            assert!(reason.starts_with(&start), "{reason}");
        }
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
