use std::future::Future;
use std::sync::Arc;

use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_crypto::{NodeKey, PrivateKey};
use nibiru_bft_p2p::{NodeInfo, Switch, SwitchBuilder};
use nibiru_bft_state::{handshake, Executor, Genesis, Store};
use nibiru_bft_types::proto::abci::ExecTxResult;
use nibiru_bft_types::{Bytes, Evidence, State, Vote};
use nibiru_node_abci::Application;
use tokio::task::{spawn_blocking, JoinHandle};

use crate::{statesync, Config, Result};

/// A running node. It follows the chain by block sync, one block behind the
/// newest, because a block is proven by the commit in the next one.
pub struct Node {
    pub store: Arc<Store>,
    pub executor: Arc<Executor>,
    pub switch: Switch,
    /// `None` once `wait` has returned its result.
    work: Option<JoinHandle<Result<()>>>,
}

impl Node {
    /// Starts on an application that is connected already.
    pub async fn start(
        config: &Config,
        app: Arc<dyn Application>,
    ) -> Result<Self> {
        let path = config.genesis_file();
        let json = std::fs::read(&path)
            .map_err(|e| format!("{}: {e}", path.display()))?;
        let genesis = Genesis::from_json(&json)?;
        let key = NodeKey::load_or_generate(&config.node_key_file())?.0;
        let database = config.database();
        if let Some(dir) = database.parent() {
            std::fs::create_dir_all(dir)?;
        }

        let store = Arc::new(Store::open(&database)?);
        if config.statesync.enable && store.state()?.is_none() {
            statesync::restore(config, &genesis, &key, &app, &store).await?;
        }

        // Replaying blocks can take a while, and all of it blocks.
        let for_peers = app.clone();
        let (store, executor, state) = spawn_blocking(move || {
            // First, because the handshake runs blocks on the application.
            let file = &genesis.state.chain_id;
            if let Some(ours) = store.state()?.map(|state| state.chain_id) {
                if ours != *file {
                    return Err(format!(
                        "database is of chain {ours:?}, genesis of {file:?}"
                    )
                    .into());
                }
            }
            let state = handshake(&*app, &store, &genesis)?;
            let executor = Executor::new(
                app,
                store.clone(),
                Arc::new(NoTxs),
                Arc::new(NoEvidence),
                None,
            );
            crate::Result::Ok((store, Arc::new(executor), state))
        })
        .await??;

        let mut builder = switch_builder(config, key, &state).await?;
        statesync::serve(config, &mut builder, for_peers)?;
        let events = builder.register(&[nibiru_bft_blocksync::CHANNEL], 100)?;
        let (switch, _) = builder.start(config.listen()?).await?;
        let sync = tokio::spawn(nibiru_bft_blocksync::follow(
            events,
            switch.clone(),
            store.clone(),
            executor.clone(),
            state,
        ));
        let work = {
            let switch = switch.clone();
            tokio::spawn(
                async move { or_stop(&switch, async { sync.await? }).await },
            )
        };
        Ok(Self {
            store,
            executor,
            switch,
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
async fn or_stop(
    switch: &Switch,
    part: impl Future<Output = Result<()>>,
) -> Result<()> {
    let ended = part.await;
    if ended.is_err() {
        switch.stop().await;
    }
    ended
}

/// A switch with this node's settings and identity, and no channels yet.
pub(crate) async fn switch_builder(
    config: &Config,
    key: PrivateKey,
    state: &State,
) -> Result<SwitchBuilder> {
    let mut info = NodeInfo::new(
        key.public().into(),
        &state.chain_id,
        &config.base.moniker,
        config.advertised(),
    );
    info.app_version = state.version.app;
    Ok(SwitchBuilder::new(config.switch().await?, key, info))
}

/// This node takes no transactions and proposes no blocks.
struct NoTxs;

impl TxPool for NoTxs {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        Box::new(NoTxs)
    }

    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        vec![]
    }
}

impl TxPoolGuard for NoTxs {
    fn update(
        &mut self,
        _: i64,
        _: &[Bytes],
        _: &[ExecTxResult],
        _: TxLimits,
    ) -> nibiru_bft::Result<()> {
        Ok(())
    }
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
