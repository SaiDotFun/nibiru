//! A key-value store behind the ABCI server, used by `client_test.go`:
//!
//!     cargo run --example kvstore -- unix:///tmp/kvstore.sock
//!
//! It answers like the Go example in `bft/abci/example/kvstore`, except that
//! its app hash covers the stored values and it asks for no commit wait. With
//! vote extensions on, each validator's extension is the height it votes for, and
//! each block starts with `extensions=HEIGHT/COUNT` for the previous height.

use bytes::Bytes;
use nibiru_node_abci::{abci::*, fit_txs, Application, Server};
use nibiru_node_types::{Error, KvRead, KvWrite, MemStore, Result};
use std::collections::hash_map::DefaultHasher;
use std::hash::{Hash, Hasher};
use std::sync::{Arc, Mutex, MutexGuard};

#[derive(Default)]
struct State {
    store: MemStore,
    height: i64,
    app_hash: u64,
    /// Written by `finalize_block`, visible after `commit`.
    staged: Option<(i64, u64, Vec<(Bytes, Bytes)>)>,
}

#[derive(Default)]
struct KvStore(Mutex<State>);

impl KvStore {
    fn state(&self) -> Result<MutexGuard<'_, State>> {
        self.0.lock().map_err(|_| Error::Store("an earlier call panicked".into()))
    }
}

/// Splits `key=value` or `key:value`; anything else is not a transaction.
fn parse(tx: &Bytes) -> Option<(Bytes, Bytes)> {
    let mut separators = tx.iter().enumerate().filter(|(_, b)| matches!(b, b'=' | b':'));
    let (at, _) = separators.next()?;
    let valid = separators.next().is_none() && at > 0 && at + 1 < tx.len();
    valid.then(|| (tx.slice(..at), tx.slice(at + 1..)))
}

fn hash_bytes(hash: u64) -> Bytes {
    Bytes::copy_from_slice(&hash.to_be_bytes())
}

fn extension(height: i64) -> Bytes {
    height.to_string().into()
}

impl Application for KvStore {
    fn info(&self, _: RequestInfo) -> Result<ResponseInfo> {
        let state = self.state()?;
        Ok(ResponseInfo {
            version: "2.0.0".into(),
            app_version: 1,
            last_block_height: state.height,
            last_block_app_hash: hash_bytes(state.app_hash),
            // `Some(0)` starts the next height at once; `None` would leave the
            // wait to the node's local config.
            next_block_commit_wait: (state.height > 0).then(CommitWait::default),
            ..Default::default()
        })
    }

    fn query(&self, request: RequestQuery) -> Result<ResponseQuery> {
        let state = self.state()?;
        let value = state.store.get(&request.data)?;
        Ok(ResponseQuery {
            log: if value.is_some() { "exists" } else { "does not exist" }.into(),
            key: request.data,
            value: value.unwrap_or_default().into(),
            height: state.height,
            ..Default::default()
        })
    }

    fn check_tx(&self, request: RequestCheckTx) -> Result<ResponseCheckTx> {
        Ok(match parse(&request.tx) {
            Some(_) => ResponseCheckTx { gas_wanted: 1, ..Default::default() },
            None => ResponseCheckTx { code: 2, ..Default::default() },
        })
    }

    fn init_chain(&self, _: RequestInitChain) -> Result<ResponseInitChain> {
        Ok(ResponseInitChain { app_hash: hash_bytes(0), ..Default::default() })
    }

    fn prepare_proposal(&self, request: RequestPrepareProposal) -> Result<ResponsePrepareProposal> {
        let voted = request.height - 1;
        let votes = request.local_last_commit.unwrap_or_default().votes;
        let count = votes.iter().filter(|v| v.vote_extension == extension(voted)).count();
        let mut txs = request.txs;
        if count > 0 {
            txs.insert(0, format!("extensions={voted}/{count}").into());
        }
        Ok(ResponsePrepareProposal { txs: fit_txs(txs, request.max_tx_bytes) })
    }

    fn extend_vote(&self, request: RequestExtendVote) -> Result<ResponseExtendVote> {
        Ok(ResponseExtendVote { vote_extension: extension(request.height) })
    }

    fn verify_vote_extension(
        &self,
        request: RequestVerifyVoteExtension,
    ) -> Result<ResponseVerifyVoteExtension> {
        use response_verify_vote_extension::VerifyStatus;
        let status = if request.vote_extension == extension(request.height) {
            VerifyStatus::Accept
        } else {
            VerifyStatus::Reject
        };
        Ok(ResponseVerifyVoteExtension { status: status.into() })
    }

    fn finalize_block(&self, request: RequestFinalizeBlock) -> Result<ResponseFinalizeBlock> {
        let mut state = self.state()?;
        let header = request.header.ok_or_else(|| Error::Invalid("no header".into()))?;
        if header.height != request.height || request.height != state.height + 1 {
            return Err(Error::Invalid(format!(
                "block {} (header {}) after height {}",
                request.height, header.height, state.height
            )));
        }
        // shortcut: DefaultHasher is not stable across Rust releases, use a
        // real digest for any store that outlives the process.
        let mut hasher = DefaultHasher::new();
        state.app_hash.hash(&mut hasher);
        let mut writes = vec![];
        let mut tx_results = vec![];
        for tx in &request.txs {
            let Some((key, value)) = parse(tx) else {
                tx_results.push(ExecTxResult { code: 2, ..Default::default() });
                continue;
            };
            (&key, &value).hash(&mut hasher);
            let attribute = |key: &str, value: &Bytes| EventAttribute {
                key: key.into(),
                value: String::from_utf8_lossy(value).into_owned(),
                index: true,
            };
            tx_results.push(ExecTxResult {
                events: vec![Event {
                    r#type: "app".into(),
                    attributes: vec![attribute("key", &key), attribute("value", &value)],
                }],
                ..Default::default()
            });
            writes.push((key, value));
        }
        let app_hash = hasher.finish();
        state.staged = Some((request.height, app_hash, writes));
        Ok(ResponseFinalizeBlock {
            tx_results,
            app_hash: hash_bytes(app_hash),
            next_block_commit_wait: Some(CommitWait { milliseconds: 0 }),
            ..Default::default()
        })
    }

    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit> {
        let mut state = self.state()?;
        let (height, app_hash, writes) = state
            .staged
            .take()
            .ok_or_else(|| Error::Invalid("commit without a finalized block".into()))?;
        for (key, value) in writes {
            state.store.set(&key, &value)?;
        }
        (state.height, state.app_hash) = (height, app_hash);
        Ok(ResponseCommit::default())
    }
}

fn main() -> std::result::Result<(), Box<dyn std::error::Error>> {
    let addr = std::env::args().nth(1).ok_or("usage: kvstore ADDRESS")?;
    let server = Server::bind(&addr)?;
    println!("listening on {addr}");
    server.serve(Arc::new(KvStore::default()))
}
