//! A key-value store behind the ABCI server, used by `client_test.go`:
//!
//!     cargo run --example kvstore -- unix:///tmp/kvstore.sock /tmp/kvstore
//!
//! A third argument, `background-sync`, lets `commit` return before its block
//! is on disk. The app stops when its stdin closes.
//!
//! It answers like the Go example in `bft/abci/example/kvstore`, except that its
//! state is a `FlatStore`, which gives the app hash and snapshots for state
//! sync, and that it asks for no commit wait. With vote extensions on, each
//! validator's extension is the height it votes for, and each block starts with
//! `extensions=HEIGHT/COUNT` for the previous height.

use bytes::Bytes;
use nibiru_node_abci::{abci::*, fit_txs, Application, Server, SnapshotAdapter};
use nibiru_node_store::{store_key, FlatStore};
use nibiru_node_types::{Batch, Error, KvRead, Result, StateStore};
use std::path::Path;
use std::sync::{Arc, Mutex, MutexGuard};

const STORE: &str = "kv";
/// Changes in every block, so that each height has its own app hash.
const HEIGHT_KEY: &[u8] = b"\0height";
const SNAPSHOT_INTERVAL: u64 = 20;
const KEEP_SNAPSHOTS: usize = 10;

struct KvStore {
    store: Arc<FlatStore>,
    snapshots: Arc<SnapshotAdapter>,
    /// Set by `finalize_block`, written by `commit`.
    staged: Mutex<Option<Staged>>,
}

struct Staged {
    height: u64,
    batch: Batch,
    app_hash: [u8; 32],
}

impl KvStore {
    fn open(dir: &Path, background_sync: bool) -> Result<Self> {
        std::fs::create_dir_all(dir)
            .map_err(|err| Error::Store(err.to_string()))?;
        let mut store = FlatStore::open(dir.join("state"), &[STORE])?;
        if background_sync {
            store = store.with_background_sync();
        }
        let snapshots = Arc::new(SnapshotAdapter::open(dir.join("snapshots"))?);
        Ok(Self {
            store: Arc::new(store),
            snapshots,
            staged: Mutex::default(),
        })
    }

    fn staged(&self) -> Result<MutexGuard<'_, Option<Staged>>> {
        self.staged
            .lock()
            .map_err(|_| Error::Store("an earlier call panicked".into()))
    }
}

/// Splits `key=value` or `key:value`; anything else is not a transaction.
fn parse(tx: &Bytes) -> Option<(Bytes, Bytes)> {
    let mut separators = tx
        .iter()
        .enumerate()
        .filter(|(_, b)| matches!(b, b'=' | b':'));
    let (at, _) = separators.next()?;
    let valid = separators.next().is_none() && at > 0 && at + 1 < tx.len();
    valid.then(|| (tx.slice(..at), tx.slice(at + 1..)))
}

fn extension(height: i64) -> Bytes {
    height.to_string().into()
}

impl Application for KvStore {
    fn info(&self, _: RequestInfo) -> Result<ResponseInfo> {
        let _no_commit = self.staged()?;
        let height = self.store.height();
        let started = height > 0;
        Ok(ResponseInfo {
            version: "2.0.0".into(),
            app_version: 1,
            last_block_height: height as i64,
            last_block_app_hash: if started {
                self.store.app_hash().to_vec().into()
            } else {
                Bytes::new()
            },
            // `Some(0)` starts the next height at once; `None` would leave the
            // wait to the node's local config.
            next_block_commit_wait: started.then(CommitWait::default),
            ..Default::default()
        })
    }

    fn query(&self, request: RequestQuery) -> Result<ResponseQuery> {
        let view = self.store.latest()?;
        let value = view.get(&store_key(STORE, &request.data))?;
        Ok(ResponseQuery {
            log: if value.is_some() {
                "exists"
            } else {
                "does not exist"
            }
            .into(),
            key: request.data,
            value: value.unwrap_or_default().into(),
            height: view.height() as i64,
            ..Default::default()
        })
    }

    fn check_tx(&self, request: RequestCheckTx) -> Result<ResponseCheckTx> {
        Ok(match parse(&request.tx) {
            Some(_) => ResponseCheckTx {
                gas_wanted: 1,
                ..Default::default()
            },
            None => ResponseCheckTx {
                code: 2,
                ..Default::default()
            },
        })
    }

    fn init_chain(&self, _: RequestInitChain) -> Result<ResponseInitChain> {
        Ok(ResponseInitChain::default())
    }

    fn prepare_proposal(
        &self,
        request: RequestPrepareProposal,
    ) -> Result<ResponsePrepareProposal> {
        let voted = request.height - 1;
        let votes = request.local_last_commit.unwrap_or_default().votes;
        let count = votes
            .iter()
            .filter(|v| v.vote_extension == extension(voted))
            .count();
        let mut txs = request.txs;
        if count > 0 {
            txs.insert(0, format!("extensions={voted}/{count}").into());
        }
        Ok(ResponsePrepareProposal {
            txs: fit_txs(txs, request.max_tx_bytes),
        })
    }

    fn extend_vote(
        &self,
        request: RequestExtendVote,
    ) -> Result<ResponseExtendVote> {
        Ok(ResponseExtendVote {
            vote_extension: extension(request.height),
        })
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
        Ok(ResponseVerifyVoteExtension {
            status: status.into(),
        })
    }

    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> Result<ResponseFinalizeBlock> {
        let mut staged = self.staged()?;
        let header = request
            .header
            .ok_or_else(|| Error::Invalid("no header".into()))?;
        let height = self.store.height() + 1;
        if header.height != request.height || request.height != height as i64 {
            return Err(Error::Invalid(format!(
                "block {} (header {}) where {height} is next",
                request.height, header.height
            )));
        }
        let mut batch = Batch::new();
        let mut tx_results = vec![];
        for tx in &request.txs {
            let Some((key, value)) = parse(tx) else {
                tx_results.push(ExecTxResult {
                    code: 2,
                    ..Default::default()
                });
                continue;
            };
            let attribute = |key: &str, value: &Bytes| EventAttribute {
                key: key.into(),
                value: String::from_utf8_lossy(value).into_owned(),
                index: true,
            };
            tx_results.push(ExecTxResult {
                events: vec![Event {
                    r#type: "app".into(),
                    attributes: vec![
                        attribute("key", &key),
                        attribute("value", &value),
                    ],
                }],
                ..Default::default()
            });
            batch.insert(store_key(STORE, &key), Some(value.to_vec()));
        }
        batch.insert(
            store_key(STORE, HEIGHT_KEY),
            Some(height.to_be_bytes().to_vec()),
        );

        // Consensus needs the app hash now, and `commit` comes only after it has
        // saved this response. Committing here instead would leave a node that
        // stops in between unable to restart.
        let app_hash = self.store.next_app_hash(height, &batch)?;
        *staged = Some(Staged {
            height,
            batch,
            app_hash,
        });
        Ok(ResponseFinalizeBlock {
            tx_results,
            app_hash: app_hash.to_vec().into(),
            next_block_commit_wait: Some(CommitWait { milliseconds: 0 }),
            ..Default::default()
        })
    }

    fn commit(&self, _: RequestCommit) -> Result<ResponseCommit> {
        let mut staged = self.staged()?;
        let staged = staged.take().ok_or_else(|| {
            Error::Invalid("commit without a finalized block".into())
        })?;
        if self.store.commit(staged.height, staged.batch)? != staged.app_hash {
            return Err(Error::Store(format!(
                "another app hash at height {}",
                staged.height
            )));
        }
        if staged.height % SNAPSHOT_INTERVAL == 0 {
            self.snapshots.create_in_background(
                &self.store,
                KEEP_SNAPSHOTS,
                |_| Ok(()),
            )?;
        }
        Ok(ResponseCommit::default())
    }

    fn list_snapshots(
        &self,
        _: RequestListSnapshots,
    ) -> Result<ResponseListSnapshots> {
        Ok(self.snapshots.list())
    }

    fn offer_snapshot(
        &self,
        request: RequestOfferSnapshot,
    ) -> Result<ResponseOfferSnapshot> {
        Ok(self.snapshots.offer(request, &self.store))
    }

    fn load_snapshot_chunk(
        &self,
        request: RequestLoadSnapshotChunk,
    ) -> Result<ResponseLoadSnapshotChunk> {
        Ok(self.snapshots.load_chunk(request))
    }

    fn apply_snapshot_chunk(
        &self,
        request: RequestApplySnapshotChunk,
    ) -> Result<ResponseApplySnapshotChunk> {
        Ok(self.snapshots.apply_chunk(request, &self.store, |_| Ok(())))
    }
}

fn main() -> std::result::Result<(), Box<dyn std::error::Error>> {
    let mut args = std::env::args().skip(1);
    let (Some(addr), Some(dir)) = (args.next(), args.next()) else {
        return Err("usage: kvstore ADDRESS DIRECTORY [background-sync]".into());
    };
    let background_sync = match args.next().as_deref() {
        None => false,
        Some("background-sync") => true,
        Some(other) => return Err(format!("unknown argument {other}").into()),
    };
    let app = KvStore::open(Path::new(&dir), background_sync)?;
    let server = Server::bind(&addr)?;
    println!("listening on {addr}");
    let store = app.store.clone();
    std::thread::spawn(move || server.serve(Arc::new(app)));
    std::io::copy(&mut std::io::stdin(), &mut std::io::sink())?;
    // The last block must be on disk before the process ends.
    Ok(store.sync()?)
}
