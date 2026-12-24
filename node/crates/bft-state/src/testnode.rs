//! One node with an application that can fail at chosen points.

use std::path::Path;
use std::sync::atomic::{AtomicI64, Ordering::SeqCst};
use std::sync::{Arc, Mutex};

use nibiru_bft::{EvidencePool, TxLimits, TxPool, TxPoolGuard};
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::{Block, BlockId, Bytes, Commit, Evidence, State, Vote};
use nibiru_node_abci::Application;
use nibiru_node_types::Error;

use crate::testutil::Chain;
use crate::{Executor, Genesis, Store};

/// What the application and the transaction pool did, in order.
pub type Log = Arc<Mutex<Vec<&'static str>>>;

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub enum FailAt {
    Finalize,
    BeforeCommit,
    AfterCommit,
}

/// Its hash covers every block it ran, so a skipped or repeated one shows.
#[derive(Default)]
pub struct App {
    /// The hash after each committed height, from `InitChain` on.
    pub committed: Mutex<Vec<(i64, Bytes)>>,
    pending: Mutex<Option<(i64, Bytes)>>,
    pub fail_at: Mutex<Option<FailAt>>,
    /// More gas for each transaction than its size.
    pub extra_gas: AtomicI64,
    pub finalized: Mutex<Vec<RequestFinalizeBlock>>,
    pub log: Log,
}

impl App {
    fn last(&self) -> (i64, Bytes) {
        self.committed
            .lock()
            .unwrap()
            .last()
            .cloned()
            .unwrap_or_default()
    }

    fn fail(&self, at: FailAt) -> Result<(), Error> {
        let mut fail_at = self.fail_at.lock().unwrap();
        if *fail_at == Some(at) {
            *fail_at = None;
            return Err(Error::Store("planned failure".into()));
        }
        Ok(())
    }

    /// Loses every block after `height`, as if it had not reached the disk.
    pub fn roll_back(&self, height: i64) {
        self.committed
            .lock()
            .unwrap()
            .retain(|(h, _)| *h <= height && height > 0);
    }
}

impl Application for App {
    fn info(&self, _: RequestInfo) -> Result<ResponseInfo, Error> {
        let (last_block_height, last_block_app_hash) = self.last();
        Ok(ResponseInfo {
            last_block_height,
            last_block_app_hash,
            ..Default::default()
        })
    }

    fn query(&self, _: RequestQuery) -> Result<ResponseQuery, Error> {
        unimplemented!()
    }

    fn check_tx(&self, _: RequestCheckTx) -> Result<ResponseCheckTx, Error> {
        unimplemented!()
    }

    fn init_chain(
        &self,
        request: RequestInitChain,
    ) -> Result<ResponseInitChain, Error> {
        assert_eq!(request.validators.len(), 4);
        assert_eq!(request.app_state_bytes, "{}");
        let app_hash = Bytes::from_static(b"start");
        self.committed.lock().unwrap().push((0, app_hash.clone()));
        Ok(ResponseInitChain {
            app_hash,
            ..Default::default()
        })
    }

    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock, Error> {
        self.fail(FailAt::Finalize)?;
        self.log.lock().unwrap().push("finalize");
        let hash = nibiru_bft_types::merkle::sha256(
            &[&self.last().1[..], &request.hash].concat(),
        );
        let app_hash = Bytes::copy_from_slice(&hash);
        *self.pending.lock().unwrap() = Some((request.height, app_hash.clone()));
        let result = |tx: &Bytes| ExecTxResult {
            gas_used: tx.len() as i64 + self.extra_gas.load(SeqCst),
            ..Default::default()
        };
        let response = ResponseFinalizeBlock {
            tx_results: request.txs.iter().map(result).collect(),
            app_hash,
            ..Default::default()
        };
        self.finalized.lock().unwrap().push(request);
        Ok(response)
    }

    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit, Error> {
        self.fail(FailAt::BeforeCommit)?;
        self.log.lock().unwrap().push("commit");
        let block = self
            .pending
            .lock()
            .unwrap()
            .take()
            .expect("nothing to commit");
        self.committed.lock().unwrap().push(block);
        self.fail(FailAt::AfterCommit)?;
        Ok(ResponseCommit { retain_height: 0 })
    }
}

/// Always offers the same transaction.
pub struct Pool(Log);

struct Guard<'a>(&'a Log);

impl TxPool for Pool {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        self.0.lock().unwrap().push("lock");
        Box::new(Guard(&self.0))
    }

    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        vec![Bytes::from_static(b"tx")]
    }
}

impl TxPoolGuard for Guard<'_> {
    fn update(
        &mut self,
        _: i64,
        txs: &[Bytes],
        results: &[ExecTxResult],
        limits: TxLimits,
    ) -> nibiru_bft::Result<()> {
        assert_eq!(txs.len(), results.len());
        assert!(limits.max_bytes > 0);
        self.0.lock().unwrap().push("update");
        Ok(())
    }
}

impl Drop for Guard<'_> {
    fn drop(&mut self) {
        self.0.lock().unwrap().push("unlock");
    }
}

pub struct NoEvidence;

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

pub struct Node {
    pub app: Arc<App>,
    pub store: Arc<Store>,
    pub executor: Executor,
    /// Its state is the node's.
    pub chain: Chain,
    genesis: Genesis,
}

impl Node {
    pub fn new(dir: &Path) -> Self {
        let app = Arc::new(App::default());
        let genesis = Genesis {
            state: Chain::new(1).state,
            app_state: Bytes::from_static(b"{}"),
        };
        Self::start(dir, app, Chain::new(1), genesis)
    }

    fn start(
        dir: &Path,
        app: Arc<App>,
        mut chain: Chain,
        genesis: Genesis,
    ) -> Self {
        let store = Arc::new(Store::open(&dir.join("bft.redb")).unwrap());
        chain.state = crate::handshake(&*app, &store, &genesis).unwrap();
        app.log.lock().unwrap().clear();
        let pool = Arc::new(Pool(app.log.clone()));
        let executor = Executor::new(
            app.clone(),
            store.clone(),
            pool,
            Arc::new(NoEvidence),
            None,
        );
        Self {
            app,
            store,
            executor,
            chain,
            genesis,
        }
    }

    /// Restarts the node from its disk. The application keeps its state.
    pub fn restart(self, dir: &Path) -> Self {
        let Self {
            app,
            store,
            executor,
            chain,
            genesis,
        } = self;
        drop((store, executor));
        *app.pending.lock().unwrap() = None;
        Self::start(dir, app, chain, genesis)
    }

    /// Proposes, checks, decides and saves the next block.
    pub fn decide(&mut self) -> (Arc<Block>, BlockId) {
        let state = &self.chain.state;
        let last = self.chain.last_commit.clone();
        let last = (last != Commit::default()).then(|| last.into());
        let proposer = state.validators.proposer().unwrap().address.clone();
        let block = self
            .executor
            .create_proposal(state, last.as_ref(), proposer)
            .unwrap();
        self.executor.validate(state, &block, true).unwrap();
        assert!(self.executor.process_proposal(state, &block).unwrap());
        let parts = block.part_set();
        let id = BlockId {
            hash: block.hash(),
            parts: parts.header().clone(),
        };
        let commit = self.chain.commit(&block, &id);
        self.store
            .save_block(&block, &parts, &commit.clone().into(), false)
            .unwrap();
        self.chain.last_commit = commit;
        (Arc::new(block), id)
    }

    pub fn run(&mut self, blocks: usize) {
        for _ in 0..blocks {
            let (block, id) = self.decide();
            self.chain.state =
                self.executor.apply(&self.chain.state, id, block).unwrap();
        }
    }
}
