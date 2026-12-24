//! Starts a node from a snapshot of the application instead of from genesis,
//! with Go's `[statesync]` settings, and serves snapshots to peers.

use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_light::{Client, Options, Provider, RpcProvider};
use nibiru_bft_light::{Trust, TrustedStates};
use nibiru_bft_p2p::{ChannelDescriptor, SwitchBuilder};
use nibiru_bft_state::{Genesis, Store};
use nibiru_bft_statesync::{Config as Limits, StateSync};
use nibiru_bft_statesync::{CHUNK_CHANNEL, SNAPSHOT_CHANNEL};
use nibiru_bft_types::State;
use nibiru_node_abci::Application;
use serde::{Deserialize, Deserializer};
use tokio::task::spawn_blocking;

use crate::config::{duration, list};
use crate::metrics::Metrics;
use crate::node::{find_peers, switch_builder};
use crate::{Config, Result};

const CHANNELS: [ChannelDescriptor; 2] = [SNAPSHOT_CHANNEL, CHUNK_CHANNEL];
/// Messages that wait for this node, from all peers together.
const QUEUE: usize = 100;

/// Go's `[statesync]` section.
#[derive(Clone, Debug, Deserialize)]
#[serde(default)]
pub struct Settings {
    pub enable: bool,
    /// Comma-separated, at least two. The first supplies the headers and the
    /// others confirm them.
    pub rpc_servers: String,
    pub trust_height: i64,
    /// In hex.
    pub trust_hash: String,
    #[serde(deserialize_with = "duration")]
    pub trust_period: Duration,
    #[serde(deserialize_with = "duration")]
    pub discovery_time: Duration,
    #[serde(deserialize_with = "duration")]
    pub chunk_request_timeout: Duration,
    #[serde(deserialize_with = "maybe_quoted")]
    pub chunk_fetchers: usize,
    pub max_snapshot_chunks: u32,
}

impl Default for Settings {
    fn default() -> Self {
        let limits = Limits::default();
        Self {
            enable: false,
            rpc_servers: String::new(),
            trust_height: 0,
            trust_hash: String::new(),
            trust_period: Duration::from_secs(168 * 3600),
            discovery_time: limits.discovery_time,
            chunk_request_timeout: limits.chunk_request_timeout,
            chunk_fetchers: limits.chunk_fetchers,
            max_snapshot_chunks: limits.max_snapshot_chunks,
        }
    }
}

/// Go writes `chunk_fetchers` in quotes, and reads it with or without them.
fn maybe_quoted<'de, D: Deserializer<'de>>(
    deserializer: D,
) -> std::result::Result<usize, D::Error> {
    #[derive(Deserialize)]
    #[serde(untagged)]
    enum Number {
        Plain(usize),
        Quoted(String),
    }
    match Number::deserialize(deserializer)? {
        Number::Plain(number) => Ok(number),
        Number::Quoted(text) => text.parse().map_err(serde::de::Error::custom),
    }
}

impl Settings {
    fn limits(&self) -> Limits {
        Limits {
            discovery_time: self.discovery_time,
            chunk_request_timeout: self.chunk_request_timeout,
            chunk_fetchers: self.chunk_fetchers,
            max_snapshot_chunks: self.max_snapshot_chunks,
        }
    }

    /// Go's `ValidateBasic`. Returns the header to trust.
    fn trust(&self) -> Result<Trust> {
        let err = |reason: &str| Err(format!("statesync.{reason}").into());
        const LEAST: Duration = Duration::from_secs(5);
        if list(&self.rpc_servers).count() < 2 {
            return err("rpc_servers needs at least two servers");
        }
        if !self.discovery_time.is_zero() && self.discovery_time < LEAST {
            return err("discovery_time must be zero or at least 5s");
        }
        if self.trust_period.is_zero() {
            return err("trust_period is missing");
        }
        if self.trust_height <= 0 {
            return err("trust_height is missing");
        }
        if self.chunk_request_timeout < LEAST {
            return err("chunk_request_timeout must be at least 5s");
        }
        if self.chunk_fetchers == 0 || self.max_snapshot_chunks == 0 {
            return err("chunk_fetchers and max_snapshot_chunks must not be 0");
        }
        if self.trust_hash.is_empty() {
            return err("trust_hash is missing");
        }
        match hex::decode(&self.trust_hash) {
            Ok(hash) if hash.len() == 32 => Ok(Trust {
                height: self.trust_height,
                hash: hash.into(),
            }),
            _ => err("trust_hash must be 32 bytes in hex"),
        }
    }

    /// Asks the servers for the trusted header.
    async fn trusted_states(&self, genesis: &State) -> Result<TrustedStates> {
        let trust = self.trust()?;
        let height = trust.height;
        let options = Options::new(self.trust_period);
        let servers = list(&self.rpc_servers)
            .map(|url| Box::new(RpcProvider::new(url)) as Box<dyn Provider>)
            .collect();
        let chain_id = genesis.chain_id.clone();
        let client = spawn_blocking(move || {
            Client::new(&chain_id, options, trust, servers)
        })
        .await?
        .map_err(|err| {
            format!(
                "statesync.rpc_servers did not confirm statesync.trust_hash \
                 at trust_height {height}: {err}"
            )
        })?;
        Ok(TrustedStates::new(client, genesis.initial_height))
    }
}

/// Fills an empty application and an empty store from a snapshot of peers. The
/// application must not have had `InitChain`. Can take many minutes.
///
/// Uses a switch of its own, which has stopped when this returns. On the switch
/// of the running node, the queues that nobody reads yet would fill up and hold
/// back the same peers.
pub(crate) async fn restore(
    config: &Config,
    genesis: &Genesis,
    key: &PrivateKey,
    app: &Arc<dyn Application>,
    store: &Arc<Store>,
    metrics: &Metrics,
) -> Result<()> {
    let settings = &config.statesync;
    let mut provider = settings.trusted_states(&genesis.state).await?;
    let (mut builder, pex) =
        switch_builder(config, key.clone(), &genesis.state).await?;
    let events = builder.register(&CHANNELS, QUEUE)?;
    let (switch, _) = builder.start(config.listen()?).await?;
    metrics.read_from(&switch, None);
    metrics.state_syncing.set(1);
    let pex = tokio::spawn(find_peers(pex, switch.clone()));
    let mut sync = StateSync::new(events, app.clone(), settings.limits());
    let restored = sync.sync(&switch, &mut provider).await;
    switch.stop().await;
    metrics.state_syncing.set(0);
    // The running node opens the address book that this saves.
    pex.await?;
    let (state, commit) = restored?;

    let height = state.last_block_height;
    let store = store.clone();
    spawn_blocking(move || {
        // The state comes last, because it is what ends the need to restore.
        store.save_seen_commit(&commit)?;
        store.bootstrap(&state)
    })
    .await??;
    tracing::info!(height, "restored a snapshot");
    Ok(())
}

/// Answers peers that want snapshots, until the switch stops.
pub(crate) fn serve(
    config: &Config,
    builder: &mut SwitchBuilder,
    app: Arc<dyn Application>,
) -> Result<()> {
    let events = builder.register(&CHANNELS, QUEUE)?;
    let limits = config.statesync.limits();
    tokio::spawn(StateSync::new(events, app, limits).serve());
    Ok(())
}

#[cfg(test)]
#[path = "statesync_test.rs"]
mod statesync_test;
