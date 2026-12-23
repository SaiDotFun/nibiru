//! A node with real files, and an application that can fail.

use std::path::{Path, PathBuf};
use std::sync::atomic::{AtomicBool, Ordering};
use std::sync::{Arc, Mutex};
use std::time::Duration;

use nibiru_bft::{
    BoxError, EvidencePool, Signer, TxLimits, TxPool, TxPoolGuard,
};
use nibiru_bft_consensus::Config;
use nibiru_bft_state::{genesis_state, init_chain_state, Executor, Store};
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::{
    merkle, Bytes, ConsensusParams, Evidence, Proposal, PublicKey, State, Time,
    Validator, ValidatorSet, Vote,
};
use nibiru_bft_wal::{FileSigner, Message, Record, Wal};
use nibiru_node_abci::Application;
use nibiru_node_types::Error;
use tempfile::TempDir;

use crate::test_locks::released;
use crate::{Listener, Parts};

/// What the application and the signer were asked, in order.
pub type Calls = Arc<Mutex<Vec<String>>>;

/// The files of one node.
pub struct Home {
    dir: TempDir,
    pub store: Arc<Store>,
    pub app: Arc<App>,
}

impl Home {
    pub fn new() -> Self {
        Self::open(Self::directory())
    }

    /// The signer and the store have their own directories, so that no part of
    /// the node syncs a file name for another one.
    pub fn directory() -> TempDir {
        let dir = tempfile::tempdir().unwrap();
        for name in ["signer", "store"] {
            std::fs::create_dir(dir.path().join(name)).unwrap();
        }
        dir
    }

    pub fn open(dir: TempDir) -> Self {
        let store = dir.path().join("store/db");
        let store = Arc::new(Store::open(&store).unwrap());
        let app = App {
            log: dir.path().join("cs.wal/wal"),
            store: store.clone(),
            calls: Calls::default(),
            fail_extend_at: Mutex::new(0),
            noting: AtomicBool::new(true),
        };
        Self {
            dir,
            store,
            app: Arc::new(app),
        }
    }

    pub fn path(&self) -> &Path {
        self.dir.path()
    }

    pub fn signer(&self) -> FileSigner {
        // Most tests have had this key's lock before.
        released();
        let path = |name| self.path().join("signer").join(name);
        FileSigner::load_or_generate(&path("key.json"), &path("state.json"))
            .unwrap()
    }

    /// Signs even what contradicts an earlier vote.
    pub fn sign_anything(&self, chain_id: &str, vote: &mut Vote) {
        let empty = r#"{"height": "0", "round": 0, "step": 0}"#;
        std::fs::write(self.path().join("signer/state.json"), empty).unwrap();
        self.signer().sign_vote(chain_id, vote).unwrap();
    }

    pub fn parts(&self, refuse: bool, listener: Listener) -> Parts {
        let executor = Executor::new(
            self.app.clone(),
            self.store.clone(),
            Arc::new(Pool),
            Arc::new(NoEvidence),
            None,
        );
        let signer = NotingSigner {
            signer: self.signer(),
            app: self.app.clone(),
            refuse,
        };
        Parts {
            log: self.app.log.clone(),
            store: self.store.clone(),
            executor: Arc::new(executor),
            signer: Some(Box::new(signer)),
            evidence: Arc::new(NoEvidence),
            listener,
        }
    }
}

/// Saves the genesis state in every home, each of which is a validator.
pub fn genesis(homes: &[&Home], vote_extensions_enable_height: i64) -> State {
    let validators = homes
        .iter()
        .map(|home| Validator::new(home.signer().public_key().unwrap(), 10))
        .collect();
    let state = genesis_state(
        "test-chain".into(),
        Time::from_unix_nanos(1_700_000_000_000_000_000),
        1,
        ConsensusParams {
            vote_extensions_enable_height,
            ..Default::default()
        },
        ValidatorSet::new(validators).unwrap(),
        Bytes::new(),
    );
    let state = init_chain_state(state, &Default::default()).unwrap();
    for home in homes {
        home.store.save_state(&state).unwrap();
    }
    state
}

pub fn config(timeout_commit: Duration) -> Config {
    let ms = Duration::from_millis;
    Config {
        timeout_propose: ms(1000),
        timeout_propose_delta: ms(100),
        timeout_prevote: ms(100),
        timeout_prevote_delta: ms(10),
        timeout_precommit: ms(100),
        timeout_precommit_delta: ms(10),
        timeout_commit,
        skip_timeout_commit: false,
        create_empty_blocks: true,
        create_empty_blocks_interval: Duration::ZERO,
    }
}

/// The last thing in the log that replay would use, or the end of a height.
fn last_logged(log: &Path) -> String {
    let mut reader = Wal::open(log)
        .unwrap()
        .after_end_height(0)
        .unwrap()
        .unwrap();
    let mut last = String::new();
    while let Some(entry) = reader.next_entry().unwrap() {
        last = match entry.record {
            Record::RoundState { .. } => continue,
            Record::Timeout { .. } => "Timeout".into(),
            Record::EndHeight(height) => format!("EndHeight {height}"),
            Record::Message {
                message: Message::Proposal(_),
                ..
            } => "Proposal".into(),
            Record::Message {
                message: Message::BlockPart { .. },
                ..
            } => "BlockPart".into(),
            Record::Message {
                message: Message::Vote(v),
                ..
            } => format!("{:?}", v.vote_type),
            Record::Message {
                message: Message::VoteSetMaj23 { .. },
                ..
            } => "PeerMaj23".into(),
        };
    }
    last
}

pub struct App {
    log: PathBuf,
    store: Arc<Store>,
    pub calls: Calls,
    pub fail_extend_at: Mutex<i64>,
    /// Note each call. Reads the whole log every time, which takes long after
    /// many heights.
    pub noting: AtomicBool,
}

impl App {
    /// Notes the call and what was on disk by then.
    fn note(&self, call: &str) {
        if !self.noting.load(Ordering::Relaxed) {
            return;
        }
        let call = format!("{call} after {}", last_logged(&self.log));
        self.calls.lock().unwrap().push(call);
    }
}

impl Application for App {
    /// It keeps nothing, so after a restart it runs every block again.
    fn info(&self, _: RequestInfo) -> Result<ResponseInfo, Error> {
        Ok(ResponseInfo::default())
    }
    fn query(&self, _: RequestQuery) -> Result<ResponseQuery, Error> {
        unimplemented!()
    }
    fn check_tx(&self, _: RequestCheckTx) -> Result<ResponseCheckTx, Error> {
        unimplemented!()
    }
    fn init_chain(
        &self,
        _: RequestInitChain,
    ) -> Result<ResponseInitChain, Error> {
        Ok(ResponseInitChain::default())
    }

    fn extend_vote(
        &self,
        request: RequestExtendVote,
    ) -> Result<ResponseExtendVote, Error> {
        if request.height == *self.fail_extend_at.lock().unwrap() {
            return Err(Error::Store("planned failure".into()));
        }
        Ok(ResponseExtendVote {
            vote_extension: Bytes::from_static(b"extension"),
        })
    }

    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock, Error> {
        assert_eq!(
            self.store.height().unwrap(),
            request.height,
            "the block is saved first"
        );
        self.note("finalize");
        let tx_results = request
            .txs
            .iter()
            .map(|_| ExecTxResult::default())
            .collect();
        let app_hash = Bytes::copy_from_slice(&merkle::sha256(&request.hash));
        Ok(ResponseFinalizeBlock {
            tx_results,
            app_hash,
            ..Default::default()
        })
    }

    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit, Error> {
        Ok(ResponseCommit { retain_height: 0 })
    }
}

struct NotingSigner {
    signer: FileSigner,
    app: Arc<App>,
    refuse: bool,
}

impl Signer for NotingSigner {
    fn public_key(&mut self) -> Result<PublicKey, BoxError> {
        self.signer.public_key()
    }

    fn sign_vote(
        &mut self,
        chain_id: &str,
        vote: &mut Vote,
    ) -> Result<(), BoxError> {
        if self.refuse {
            return Err("refused".into());
        }
        self.app.note(&format!("sign {:?}", vote.vote_type));
        self.signer.sign_vote(chain_id, vote)
    }

    fn sign_proposal(
        &mut self,
        chain_id: &str,
        proposal: &mut Proposal,
    ) -> Result<(), BoxError> {
        self.app.note("sign Proposal");
        self.signer.sign_proposal(chain_id, proposal)
    }
}

/// Always offers a transaction that fills three block parts.
pub struct Pool;

impl TxPool for Pool {
    fn lock(&self) -> Box<dyn TxPoolGuard + '_> {
        Box::new(Pool)
    }
    fn reap(&self, _: i64, _: i64) -> Vec<Bytes> {
        // The form that Go's example application accepts.
        vec![[&b"key="[..], &[b'x'; 150_000]].concat().into()]
    }
}

impl TxPoolGuard for Pool {
    fn update(
        &mut self,
        _: i64,
        _: &[Bytes],
        _: &[ExecTxResult],
        _: TxLimits,
    ) -> Result<(), BoxError> {
        Ok(())
    }
}

pub struct NoEvidence;

impl EvidencePool for NoEvidence {
    fn pending(&self, _: i64) -> (Vec<Evidence>, i64) {
        (vec![], 0)
    }
    fn check(&self, _: &[Evidence]) -> Result<(), BoxError> {
        Ok(())
    }
    fn update(&self, _: &State, _: &[Evidence]) {}
    fn report_conflicting_votes(&self, _: Vote, _: Vote) {}
}
