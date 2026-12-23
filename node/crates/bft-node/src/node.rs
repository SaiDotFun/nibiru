use std::future::Future;
use std::sync::Arc;

use nibiru_bft::EvidencePool;
use nibiru_bft_crypto::{NodeKey, PrivateKey};
use nibiru_bft_mempool::{self as mempool, Pool};
use nibiru_bft_p2p::{NodeId, NodeInfo, Switch, SwitchBuilder};
use nibiru_bft_pex::Pex;
use nibiru_bft_state::{handshake, tx_limits, Executor, Genesis, Store};
use nibiru_bft_types::{Evidence, State, Vote};
use nibiru_node_abci::Application;
use tokio::sync::oneshot;
use tokio::task::{spawn_blocking, JoinHandle};

use crate::metrics::Metrics;
use crate::validator::{
    check_mainnet, refuse_mainnet, refuse_mainnet_application, Validator,
};
use crate::{statesync, Config, Result};

/// What a node does once it has caught up.
#[derive(Clone, Copy, Debug, Default, PartialEq, Eq)]
pub enum Role {
    /// Goes on by block sync, one block behind the newest, because a block is
    /// proven by the commit in the next one.
    #[default]
    Follower,
    /// Takes part in consensus. Signs, if it is in the validator set.
    Validator,
}

pub struct Node {
    pub store: Arc<Store>,
    pub executor: Arc<Executor>,
    pub switch: Switch,
    /// Takes transactions and passes them on to peers. The node stops if the
    /// application fails to check one.
    pub txs: Arc<Pool>,
    /// `None` once `wait` has returned its result.
    work: Option<JoinHandle<Result<()>>>,
}

impl Node {
    /// Starts on an application that is connected already.
    pub async fn start(
        config: &Config,
        app: Arc<dyn Application>,
        role: Role,
    ) -> Result<Self> {
        let path = config.genesis_file();
        let json = std::fs::read(&path)
            .map_err(|e| format!("{}: {e}", path.display()))?;
        let genesis = Genesis::from_json(&json)
            .map_err(|e| format!("{}: {e}", path.display()))?;
        if role == Role::Validator {
            refuse_mainnet(&genesis.state.chain_id)?;
            refuse_mainnet_application(&app).await?;
        }
        let database = config.database();
        if let Some(dir) = database.parent() {
            std::fs::create_dir_all(dir)?;
        }
        let mut store = Store::open(&database).map_err(|e| {
            format!(
                "{}: {e} (if another node runs in this home, stop it first)",
                database.display()
            )
        })?;
        if config.storage.discard_abci_responses {
            store = store.discard_results();
        }
        let store = Arc::new(store);
        if role == Role::Validator {
            if let Some(state) = store.state()? {
                refuse_mainnet(&state.chain_id)?;
            }
            check_mainnet(&genesis.state.chain_id, &app).await?;
        }
        let key = NodeKey::load_or_generate(&config.node_key_file())?.0;
        let settings = &config.instrumentation;
        let metrics = Arc::new(Metrics::new(
            &settings.namespace,
            &genesis.state.chain_id,
        )?);
        // Early, because a restore or a replay can take long. Every return
        // drops it, and that ends it.
        let mut server = metrics.clone().serve(settings).await;

        if config.statesync.enable && store.state()?.is_none() {
            statesync::restore(config, &genesis, &key, &app, &store, &metrics)
                .await?;
        }

        // Replaying blocks can take a while, and all of it blocks.
        let opened = {
            let (config, app, store) =
                (config.clone(), app.clone(), store.clone());
            spawn_blocking(move || {
                // First, because the handshake runs blocks on the application.
                let file = &genesis.state.chain_id;
                if let Some(ours) = store.state()?.map(|state| state.chain_id) {
                    if ours != *file {
                        return Err(format!(
                            "the database is of chain {ours:?}, but {} is of \
                             {file:?}. Use the genesis file of {ours:?}, or \
                             another home",
                            config.genesis_file().display()
                        )
                        .into());
                    }
                }
                let state = handshake(&*app, &store, &genesis)?;
                let txs = Arc::new(Pool::new(
                    app,
                    config.mempool.pool(),
                    state.last_block_height,
                    tx_limits(&state)?,
                ));
                let validator = match role {
                    Role::Follower => None,
                    Role::Validator => {
                        Some(Validator::open(&config, &store, txs.clone())?)
                    }
                };
                crate::Result::Ok((state, txs, validator))
            })
        };
        let (state, txs, mut validator) = opened.await??;
        metrics.start_at(&state);

        let evidence: Arc<dyn EvidencePool> = match &validator {
            Some(validator) => validator.evidence(),
            None => Arc::new(NoEvidence),
        };
        let tolerance = Some(config.consensus.block_time_tolerance);
        let executor = Arc::new(Executor::new(
            app.clone(),
            store.clone(),
            txs.clone(),
            evidence,
            tolerance,
        ));

        let (mut builder, pex) = switch_builder(config, key, &state).await?;
        statesync::serve(config, &mut builder, app)?;
        let events = builder.register(&[nibiru_bft_blocksync::CHANNEL], 100)?;
        let channel = mempool::channel(&config.mempool.pool());
        let tx_events = builder.register(&[channel], 100)?;
        if let Some(validator) = &mut validator {
            validator.register(&mut builder)?;
        }
        let started = builder.start(config.listen()?).await;
        let (switch, _) = started.map_err(|e| match e {
            nibiru_bft_p2p::Error::Io(e) => {
                format!("cannot listen on p2p.laddr {}: {e}", config.p2p.laddr)
                    .into()
            }
            e => crate::BoxError::from(e),
        })?;
        let pex = tokio::spawn(find_peers(pex, switch.clone()));

        metrics.read_from(&switch, Some(txs.clone()));
        if settings.prometheus {
            let blocks = executor.subscribe_runs();
            switch.spawn(metrics.clone().watch_blocks(blocks, store.clone()));
        }
        let passing = tokio::spawn(mempool::gossip(tx_events, txs.clone()));
        let work = match validator {
            None => {
                let sync = tokio::spawn(nibiru_bft_blocksync::follow(
                    events,
                    switch.clone(),
                    store.clone(),
                    executor.clone(),
                    state,
                    metrics.block_syncing(),
                ));
                let switch = switch.clone();
                tokio::spawn(async move {
                    or_stop(&switch, async { sync.await? }).await
                })
            }
            Some(validator) => {
                let (hand_over, synced) = oneshot::channel();
                let sync = nibiru_bft_blocksync::catch_up(
                    events,
                    switch.clone(),
                    store.clone(),
                    executor.clone(),
                    state,
                    validator.address(),
                    hand_over,
                );
                let consensus = validator.run(
                    switch.clone(),
                    store.clone(),
                    executor.clone(),
                    synced,
                    metrics,
                );
                tokio::spawn(run_both(switch.clone(), sync, consensus))
            }
        };
        let stop = switch.clone();
        let work = tokio::spawn(async move {
            let pex = or_stop(&stop, async { Ok(pex.await?) });
            let passing = or_stop(&stop, async { passing.await? });
            let (work, pex, passing) = tokio::join!(work, pex, passing);
            server.shutdown().await;
            work?.and(pex).and(passing)
        });
        Ok(Self {
            store,
            executor,
            switch,
            txs,
            work: Some(work),
        })
    }

    /// Runs until a part fails, and returns why. By then every part has ended
    /// and every connection is closed.
    pub async fn wait(&mut self) -> Result<()> {
        let Some(work) = &mut self.work else {
            return Ok(());
        };
        let ended = work.await;
        self.work = None;
        ended?
    }

    /// Finishes the block in progress and closes every connection. Returns an
    /// error that `wait` has not returned.
    pub async fn stop(self) -> Result<()> {
        // Everything ends when the switch closes the queues.
        self.switch.stop().await;
        match self.work {
            Some(work) => work.await?,
            None => Ok(()),
        }
    }
}

/// Stops the switch if `part` fails.
pub(crate) async fn or_stop(
    switch: &Switch,
    part: impl Future<Output = Result<()>>,
) -> Result<()> {
    let ended = part.await;
    if ended.is_err() {
        switch.stop().await;
    }
    ended
}

/// Returns only when both have ended, because consensus can sign until then. If
/// one fails, the other ends because the switch stops and closes its queues.
async fn run_both(
    switch: Switch,
    sync: impl Future<Output = Result<()>> + Send + 'static,
    consensus: impl Future<Output = Result<()>> + Send + 'static,
) -> Result<()> {
    // As tasks, so that a panic in one does not drop the other.
    let (sync, consensus) = (tokio::spawn(sync), tokio::spawn(consensus));
    let (sync, consensus) = tokio::join!(
        or_stop(&switch, async { sync.await? }),
        or_stop(&switch, async { consensus.await? }),
    );
    sync.and(consensus)
}

/// Trades addresses and dials new peers until the switch stops, then saves the
/// address book. Does nothing if that is turned off.
pub(crate) async fn find_peers(pex: Option<Pex>, switch: Switch) {
    if let Some(pex) = pex {
        pex.run(switch).await;
    }
}

/// A switch with this node's settings and identity, and no channels yet except
/// the one of the peer exchange, which is for [`find_peers`].
pub(crate) async fn switch_builder(
    config: &Config,
    key: PrivateKey,
    state: &State,
) -> Result<(SwitchBuilder, Option<Pex>)> {
    let id = NodeId::from(key.public());
    let mut info = NodeInfo::new(
        id,
        &state.chain_id,
        &config.base.moniker,
        config.advertised(),
    );
    info.app_version = state.version.app;
    let mut builder = SwitchBuilder::new(config.switch().await?, key, info);
    let pex = match config.pex(id).await? {
        Some((book, config)) => {
            Some(Pex::register(&mut builder, Arc::new(book), config)?)
        }
        None => None,
    };
    Ok((builder, pex))
}

/// Accepts all evidence. That is safe only for blocks that validators have
/// already committed. A node that votes needs the real pool.
struct NoEvidence;

impl EvidencePool for NoEvidence {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }

    fn check(&self, _: &[Evidence]) -> nibiru_bft::Result<()> {
        Ok(())
    }

    fn update(&self, _: &State, _: &[Evidence]) {}

    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}

#[cfg(test)]
mod tests {
    use std::sync::atomic::{AtomicBool, Ordering};
    use std::time::Duration;

    use nibiru_bft_p2p::SwitchConfig;
    use nibiru_bft_types::proto::abci::*;
    use nibiru_node_types::Result as AppResult;

    use super::*;

    /// Runs a consensus thread that goes on for a while after the switch has
    /// closed its queue, next to `sync`.
    async fn fail(sync: impl Future<Output = Result<()>> + Send + 'static) {
        let key = PrivateKey::generate();
        let id = NodeId::from(key.public());
        let info = NodeInfo::new(id, "net", "test", "tcp://127.0.0.1:26656");
        let mut builder = SwitchBuilder::new(SwitchConfig::default(), key, info);
        let mut events = builder
            .register(&[nibiru_bft_blocksync::CHANNEL], 1)
            .unwrap();
        let (switch, _) = builder.start(None).await.unwrap();
        let ended = Arc::new(AtomicBool::new(false));
        let consensus = {
            let ended = ended.clone();
            async move {
                spawn_blocking(move || {
                    while events.blocking_recv().is_some() {}
                    std::thread::sleep(Duration::from_millis(200));
                    ended.store(true, Ordering::SeqCst);
                })
                .await?;
                Ok(())
            }
        };
        let both = run_both(switch, sync, consensus);
        let result = tokio::time::timeout(Duration::from_secs(20), both)
            .await
            .expect("both end");
        assert!(result.is_err());
        assert!(ended.load(Ordering::SeqCst), "consensus could still sign");
    }

    #[tokio::test(flavor = "multi_thread")]
    async fn waits_for_consensus_when_block_sync_fails() {
        fail(async { Err("the disk is full".into()) }).await;
        fail(async { panic!("a bug in block sync") }).await;
    }

    /// Any call is a failure.
    struct Untouched;

    impl Application for Untouched {
        fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
            panic!("info")
        }
        fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
            panic!("query")
        }
        fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
            panic!("check_tx")
        }
        fn init_chain(
            &self,
            _: RequestInitChain,
        ) -> AppResult<ResponseInitChain> {
            panic!("init_chain")
        }
        fn finalize_block(
            &self,
            _: RequestFinalizeBlock,
        ) -> AppResult<ResponseFinalizeBlock> {
            panic!("finalize_block")
        }
        fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
            panic!("commit")
        }
    }

    /// A home with the genesis file of a test chain.
    fn home() -> (tempfile::TempDir, Config) {
        let home = tempfile::tempdir().unwrap();
        for dir in ["config", "data"] {
            std::fs::create_dir(home.path().join(dir)).unwrap();
        }
        std::fs::write(home.path().join("config/config.toml"), "").unwrap();
        let config = Config::load(home.path()).unwrap();
        let json = include_bytes!("../../bft/testdata/chain/genesis.json");
        std::fs::write(config.genesis_file(), json).unwrap();
        (home, config)
    }

    /// Why a follower does not start.
    async fn refusal(config: &Config) -> String {
        let app = Arc::new(Untouched);
        let started = Node::start(config, app, Role::Follower).await;
        started.err().expect("it does not start").to_string()
    }

    #[tokio::test]
    async fn says_which_file_stops_it() {
        let (_home, config) = home();
        let running = Store::open(&config.database()).unwrap();
        let reason = refusal(&config).await;
        assert!(reason.contains("bft.redb"), "{reason}");
        assert!(reason.contains("stop it first"), "{reason}");
        drop(running);
        crate::test_locks::released();

        std::fs::write(config.genesis_file(), "{}").unwrap();
        let reason = refusal(&config).await;
        assert!(reason.contains("genesis.json"), "{reason}");
    }

    #[tokio::test]
    async fn refuses_the_database_of_another_chain_before_any_replay() {
        let (_home, config) = home();
        let json = std::fs::read(config.genesis_file()).unwrap();
        let mut state = Genesis::from_json(&json).unwrap().state;
        state.chain_id = "other".into();
        let store = Store::open(&config.database()).unwrap();
        store.save_state(&state).unwrap();
        drop(store);
        crate::test_locks::released();

        let reason = refusal(&config).await;
        assert!(reason.contains("database is of chain"), "{reason}");
    }
}
