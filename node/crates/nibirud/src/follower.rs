//! Follows a chain whose blocks others make, by block sync. This node neither
//! votes nor proposes.

use std::path::Path;
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_node::{Node, Role};
use nibiru_node::NodeApp;
use tokio::sync::oneshot;

use crate::config::BftConfig;
use crate::{Result, DATA};

pub struct Follower {
    pub node: Node,
    /// Whether peers have blocks that this node lacks.
    pub catching_up: Arc<AtomicBool>,
}

impl Follower {
    pub async fn start(
        home: &Path,
        config: &BftConfig,
        app: Arc<NodeApp>,
    ) -> Result<Self> {
        let mut settings = nibiru_bft_node::Config {
            home: home.into(),
            ..Default::default()
        };
        settings.base.moniker = config.moniker.clone();
        settings.base.db_dir = DATA.into();
        if let Some(p2p) = &config.p2p {
            settings.p2p.laddr = p2p.laddr.clone();
            settings.p2p.persistent_peers = p2p.persistent_peers.clone();
        }
        // On a localnet the persistent peers are all there is, and they share an
        // address.
        settings.p2p.pex = false;
        settings.p2p.allow_duplicate_ip = true;
        Ok(Self {
            node: Node::start(&settings, app, Role::Follower).await?,
            catching_up: Arc::new(AtomicBool::new(true)),
        })
    }

    /// Runs until the sender of `stop` is gone. An error means that the node
    /// cannot go on, for example because its application has another hash than
    /// the chain.
    pub async fn run(mut self, mut stop: oneshot::Receiver<()>) -> Result<()> {
        // shortcut: asks once a second, until block sync says itself whether it
        // has caught up (`syncing`, on b5's metrics branch).
        let mut ticks = tokio::time::interval(Duration::from_secs(1));
        loop {
            tokio::select! {
                ended = self.node.wait() => {
                    let state = self.node.store.state()?;
                    let last = state.map_or(0, |s| s.last_block_height);
                    let why = ended.err().unwrap_or("it ended".into());
                    return Err(format!(
                        "block sync stopped after block {last}: {why}"
                    )
                    .into());
                }
                _ = &mut stop => return self.node.stop().await,
                _ = ticks.tick() => {
                    let behind = self.is_behind()?;
                    self.catching_up.store(behind, Ordering::Relaxed);
                }
            }
        }
    }

    /// The newest block waits for the next one, which proves it.
    fn is_behind(&self) -> Result<bool> {
        let peers = self.node.switch.peers();
        let best = peers.iter().map(|peer| peer.height()).max().unwrap_or(0);
        Ok(best == 0 || self.node.store.height()? + 1 < best)
    }
}
