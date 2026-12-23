//! Restores a snapshot from and to a live Go node, which needs `go`, and
//! between Rust nodes.

use std::process::Stdio;
use std::sync::{Mutex, MutexGuard};

use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{NetAddress, NodeInfo, SwitchBuilder, SwitchConfig};
use nibiru_bft_types::proto::abci;
use sha2::{Digest, Sha256};
use tokio::io::{AsyncBufReadExt, BufReader, Lines};
use tokio::process::{Child, ChildStdout, Command};

use super::*;

type AppResult<T> = nibiru_node_types::Result<T>;

const HEIGHT: u64 = 5;
const FORMAT: u32 = 1;
const CHUNKS: u32 = 9;

/// Must match the function of that name in `testdata/gosnap`.
fn chunk(index: u32) -> Vec<u8> {
    vec![index as u8; 1 + index as usize * 100_000]
}

fn app_hash() -> Bytes {
    let all: Vec<u8> = (0..CHUNKS).flat_map(chunk).collect();
    Sha256::digest(all).to_vec().into()
}

fn snapshot(height: u64, format: u32) -> abci::Snapshot {
    abci::Snapshot {
        height,
        format,
        chunks: CHUNKS,
        hash: "hash".into(),
        metadata: "metadata".into(),
    }
}

/// Offers `offers`, but has the chunks of only one of them. When it restores,
/// it refuses other formats, and asks once for a retry and a refetch.
#[derive(Default)]
struct App {
    offers: Vec<abci::Snapshot>,
    restored: Mutex<Restored>,
}

#[derive(Default)]
struct Restored {
    chunks: Vec<Bytes>,
    /// Height and format of each snapshot offered to it.
    offered: Vec<(u64, u32)>,
    /// The index of each chunk it got.
    calls: Vec<u32>,
}

impl App {
    fn restored(&self) -> MutexGuard<'_, Restored> {
        self.restored.lock().unwrap()
    }
}

impl Application for App {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        let all = self.restored().chunks.concat();
        Ok(ResponseInfo {
            last_block_height: HEIGHT as i64,
            last_block_app_hash: Sha256::digest(all).to_vec().into(),
            next_block_commit_wait: Some(CommitWait { milliseconds: 70 }),
            ..Default::default()
        })
    }

    fn list_snapshots(
        &self,
        _: RequestListSnapshots,
    ) -> AppResult<ResponseListSnapshots> {
        Ok(ResponseListSnapshots {
            snapshots: self.offers.clone(),
        })
    }

    fn load_snapshot_chunk(
        &self,
        r: RequestLoadSnapshotChunk,
    ) -> AppResult<ResponseLoadSnapshotChunk> {
        let known = (r.height, r.format) == (HEIGHT, FORMAT);
        let chunk = if known { chunk(r.chunk) } else { vec![] };
        Ok(ResponseLoadSnapshotChunk {
            chunk: chunk.into(),
        })
    }

    fn offer_snapshot(
        &self,
        r: RequestOfferSnapshot,
    ) -> AppResult<ResponseOfferSnapshot> {
        assert_eq!(r.app_hash, app_hash());
        let offer = r.snapshot.unwrap();
        let mut restored = self.restored();
        restored.offered.push((offer.height, offer.format));
        let result = if offer.format == FORMAT {
            assert_eq!(offer, snapshot(offer.height, FORMAT));
            Offered::Accept
        } else {
            Offered::RejectFormat
        };
        Ok(ResponseOfferSnapshot {
            result: result.into(),
        })
    }

    fn apply_snapshot_chunk(
        &self,
        r: RequestApplySnapshotChunk,
    ) -> AppResult<ResponseApplySnapshotChunk> {
        let mut restored = self.restored();
        restored.calls.push(r.index);
        let mut answer = ResponseApplySnapshotChunk::default();
        answer.set_result(Applied::Accept);
        let calls = restored.calls.iter().filter(|i| **i == r.index).count();
        match (r.index, calls) {
            (2, 1) => answer.set_result(Applied::Retry),
            (4, 1) => {
                answer.set_result(Applied::Retry);
                answer.refetch_chunks = vec![4];
            }
            _ => {
                assert_eq!(r.index as usize, restored.chunks.len());
                restored.chunks.push(r.chunk);
            }
        }
        Ok(answer)
    }

    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        unimplemented!()
    }
    fn finalize_block(
        &self,
        _: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        unimplemented!()
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        unimplemented!()
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        unimplemented!()
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        unimplemented!()
    }
}

fn trusted_state(height: i64, app_hash: Bytes) -> State {
    State {
        version: Default::default(),
        software: String::new(),
        chain_id: "chain".into(),
        initial_height: 1,
        last_block_height: height,
        last_block_id: Default::default(),
        last_block_time: Default::default(),
        next_validators: Default::default(),
        validators: Default::default(),
        last_validators: Default::default(),
        last_height_validators_changed: 1,
        consensus_params: Default::default(),
        last_height_consensus_params_changed: 1,
        last_results_hash: Bytes::new(),
        app_hash,
        next_block_commit_wait_millis: None,
    }
}

/// Stands in for the light client.
struct Trusted;

impl StateProvider for Trusted {
    async fn state_at(
        &mut self,
        height: i64,
    ) -> Result<(State, Commit), ProviderError> {
        let commit = Commit {
            height,
            ..Default::default()
        };
        Ok((trusted_state(height, app_hash()), commit))
    }
}

async fn start(app: Arc<App>) -> (Switch, NetAddress, StateSync) {
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let info = NodeInfo::new(id, "chain", "test", "tcp://127.0.0.1:26656");
    let config = SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(config, key, info);
    let events = builder
        .register(&[SNAPSHOT_CHANNEL, CHUNK_CHANNEL], 100)
        .unwrap();
    let (switch, addr) = builder
        .start(Some(([127, 0, 0, 1], 0).into()))
        .await
        .unwrap();
    let config = Config {
        discovery_time: MIN_DISCOVERY,
        ..Default::default()
    };
    let node = StateSync::new(events, app, config);
    (switch, NetAddress::new(id, addr.unwrap()), node)
}

/// A live Go node. It ends when dropped, because its input closes.
struct GoNode {
    _process: Child,
    lines: Lines<BufReader<ChildStdout>>,
    addr: NetAddress,
}

async fn start_go(args: &[&str]) -> GoNode {
    let mut process = Command::new("go")
        .args(["run", "./node/crates/bft-statesync/testdata/gosnap"])
        .args(args)
        .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .expect("this test needs `go`");
    let mut lines = BufReader::new(process.stdout.take().unwrap()).lines();
    let addr = lines.next_line().await.unwrap();
    let addr = addr.expect("gosnap failed, see its output");
    GoNode {
        _process: process,
        lines,
        addr: NetAddress::resolve(&addr).await.unwrap(),
    }
}

/// Restores from the node at `from` and returns the application.
async fn restore(from: NetAddress) -> Arc<App> {
    let app = Arc::new(App::default());
    let (switch, _, mut node) = start(app.clone()).await;
    switch.dial(from).await.unwrap();
    let mut trusted = Trusted;
    let sync = node.sync(&switch, &mut trusted);
    let sync = timeout(Duration::from_secs(60), sync).await;
    let (state, commit) = sync.expect("sync takes too long").unwrap();
    assert_eq!(state.last_block_height, HEIGHT as i64);
    assert_eq!(state.next_block_commit_wait_millis, Some(70));
    assert_eq!(commit.height, HEIGHT as i64);
    assert_eq!(app.restored().calls, [0, 1, 2, 2, 3, 4, 4, 5, 6, 7, 8]);
    switch.stop().await;
    app
}

#[tokio::test(flavor = "multi_thread")]
async fn restores_from_a_go_node() {
    let go = start_go(&[]).await;
    let app = restore(go.addr).await;
    // Go offers both formats, and the newer one comes first.
    assert_eq!(app.restored().offered, [(HEIGHT, 2), (HEIGHT, FORMAT)]);
}

#[tokio::test(flavor = "multi_thread")]
async fn a_go_node_restores_from_us() {
    let app = App {
        offers: vec![snapshot(HEIGHT, FORMAT), snapshot(HEIGHT, 2)],
        ..Default::default()
    };
    let (_switch, addr, node) = start(Arc::new(app)).await;
    tokio::spawn(node.serve());
    let mut go = start_go(&["-dial", &addr.to_string()]).await;
    let line = timeout(Duration::from_secs(60), go.lines.next_line()).await;
    let line = line.expect("sync takes too long").unwrap();
    assert_eq!(line, Some(HEIGHT.to_string()));
}

#[tokio::test(flavor = "multi_thread")]
async fn gives_up_on_a_snapshot_without_chunks() {
    let app = App {
        offers: vec![snapshot(HEIGHT, FORMAT), snapshot(9, FORMAT)],
        ..Default::default()
    };
    let (_switch, addr, node) = start(Arc::new(app)).await;
    tokio::spawn(node.serve());
    let app = restore(addr).await;
    assert_eq!(app.restored().offered, [(9, FORMAT), (HEIGHT, FORMAT)]);
}

#[tokio::test(flavor = "multi_thread")]
async fn fails_without_snapshots_if_told_not_to_wait() {
    let (switch, _, mut node) = start(Arc::new(App::default())).await;
    node.config.discovery_time = Duration::ZERO;
    let result = node.sync(&switch, &mut Trusted).await;
    assert!(matches!(result, Err(Error::NoSnapshot)));
    switch.stop().await;
    node.config.discovery_time = MIN_DISCOVERY;
    let result = node.sync(&switch, &mut Trusted).await;
    assert!(matches!(result, Err(Error::Stopped)));
}

#[test]
fn compares_the_application_with_the_trusted_state() {
    let mut state = trusted_state(5, "hash".into());
    let good = ResponseInfo {
        last_block_height: 5,
        last_block_app_hash: "hash".into(),
        ..Default::default()
    };
    check_restored(&mut state, &good).unwrap();
    assert_eq!(state.next_block_commit_wait_millis, None);
    let too_long = CommitWait {
        milliseconds: MAX_COMMIT_WAIT_MILLIS + 1,
    };
    for wrong in [
        ResponseInfo {
            app_version: 1,
            ..good.clone()
        },
        ResponseInfo {
            last_block_height: 4,
            ..good.clone()
        },
        ResponseInfo {
            last_block_app_hash: Bytes::new(),
            ..good.clone()
        },
        ResponseInfo {
            next_block_commit_wait: Some(too_long),
            ..good
        },
    ] {
        check_restored(&mut state, &wrong).unwrap_err();
    }
}
