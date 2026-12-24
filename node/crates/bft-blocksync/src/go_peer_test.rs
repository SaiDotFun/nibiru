//! Syncs the chain that Go validators recorded (`bft/testdata/record`) from a
//! live Go node, and serves it to one.

use std::path::Path;
use std::process::Stdio;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_p2p::NetAddress;
use nibiru_bft_state::{handshake, Executor, Genesis, Store};
use nibiru_bft_types::proto::{abci::*, types as pb, Message as _};
use nibiru_bft_types::*;
use nibiru_node_abci::Application;
use tempfile::TempDir;
use tokio::io::{AsyncBufReadExt, BufReader, Lines};
use tokio::process::{Child, ChildStdout, Command};
use tokio::time::{sleep, timeout};

use crate::follow;
use crate::follow_test::{start, AppResult, Empty};

const CHAIN: &str =
    concat!(env!("CARGO_MANIFEST_DIR"), "/../bft/testdata/chain");
const RECORDED: usize = 16;
/// The last block has no successor to prove it.
const SYNCED: usize = RECORDED - 1;

struct Recorded {
    block: Block,
    seen: Commit,
    results: ResponseFinalizeBlock,
}

fn recorded() -> Vec<Recorded> {
    let mut file =
        Bytes::from(std::fs::read(format!("{CHAIN}/blocks")).unwrap());
    let mut chain = vec![];
    while !file.is_empty() {
        let block = pb::Block::decode_length_delimited(&mut file).unwrap();
        let seen = pb::Commit::decode_length_delimited(&mut file).unwrap();
        chain.push(Recorded {
            block: block.try_into().unwrap(),
            seen: seen.try_into().unwrap(),
            results: ResponseFinalizeBlock::decode_length_delimited(&mut file)
                .unwrap(),
        });
    }
    assert_eq!(chain.len(), RECORDED);
    chain
}

/// Answers as Go's application did, if it gets the same blocks.
struct Replay(Vec<Recorded>);

impl Application for Replay {
    fn info(&self, _: RequestInfo) -> AppResult<ResponseInfo> {
        Ok(ResponseInfo {
            app_version: self.0[0].block.header.version.app,
            ..Default::default()
        })
    }
    fn init_chain(&self, _: RequestInitChain) -> AppResult<ResponseInitChain> {
        Ok(ResponseInitChain {
            app_hash: self.0[0].block.header.app_hash.clone(),
            ..Default::default()
        })
    }
    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        let recorded = &self.0[request.height as usize - 1];
        assert_eq!(request.hash, recorded.block.hash());
        assert_eq!(request.txs, recorded.block.txs);
        Ok(recorded.results.clone())
    }
    fn commit(&self, _: RequestCommit) -> AppResult<ResponseCommit> {
        Ok(Default::default())
    }
    fn query(&self, _: RequestQuery) -> AppResult<ResponseQuery> {
        unimplemented!()
    }
    fn check_tx(&self, _: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        unimplemented!()
    }
}

struct Node {
    store: Arc<Store>,
    executor: Arc<Executor>,
    state: State,
    _dir: TempDir,
}

/// A node at genesis.
fn node() -> Node {
    let dir = tempfile::tempdir().unwrap();
    let store = Arc::new(Store::open(&dir.path().join("bft.redb")).unwrap());
    let json = std::fs::read(format!("{CHAIN}/genesis.json")).unwrap();
    let app = Arc::new(Replay(recorded()));
    let genesis = Genesis::from_json(&json).unwrap();
    let state = handshake(&*app, &store, &genesis).unwrap();
    let empty = Arc::new(Empty);
    let executor = Executor::new(app, store.clone(), empty.clone(), empty, None);
    Node {
        store,
        executor: Arc::new(executor),
        state,
        _dir: dir,
    }
}

/// A live Go node. It ends when dropped, because its input closes.
struct GoNode {
    _process: Child,
    lines: Lines<BufReader<ChildStdout>>,
    addr: NetAddress,
}

async fn start_go(args: &[&str]) -> GoNode {
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    let mut process = Command::new("go")
        .args(["run", "./node/crates/bft-blocksync/testdata/gosync"])
        .args(["-chain", CHAIN])
        .args(args)
        .current_dir(root)
        .stdin(Stdio::piped())
        .stdout(Stdio::piped())
        .spawn()
        .expect("this test needs `go`");
    let mut lines = BufReader::new(process.stdout.take().unwrap()).lines();
    let addr = lines.next_line().await.unwrap();
    let addr = addr.expect("gosync failed, see its output");
    GoNode {
        _process: process,
        lines,
        addr: NetAddress::resolve(&addr).await.unwrap(),
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn syncs_from_a_go_node() {
    let go = start_go(&["-load"]).await;
    let Node {
        store,
        executor,
        state,
        _dir,
    } = node();
    let (switch, _, events) = start(vec![go.addr]).await;
    let running = tokio::spawn(follow(
        events,
        switch.clone(),
        store.clone(),
        executor,
        state,
        Arc::default(),
    ));
    let height = || store.state().unwrap().unwrap().last_block_height;
    let synced = async {
        while height() < SYNCED as i64 {
            sleep(Duration::from_millis(20)).await;
        }
    };
    timeout(Duration::from_secs(30), synced)
        .await
        .unwrap_or_else(|_| panic!("stuck at height {}", height()));
    // Still a welcome peer after the last block and more status requests.
    sleep(Duration::from_secs(3)).await;
    assert!(switch.peer(&go.addr.id).is_some(), "Go hung up");
    switch.stop().await;
    running.await.unwrap().unwrap();

    let chain = recorded();
    for (i, pair) in chain.windows(2).enumerate() {
        let height = i as i64 + 1;
        assert_eq!(store.block(height).unwrap().as_ref(), Some(&pair[0].block));
        assert_eq!(
            store.seen_commit(height).unwrap().as_ref(),
            Some(&pair[1].block.last_commit)
        );
    }
    let state = store.state().unwrap().unwrap();
    assert_eq!(state.last_block_height, SYNCED as i64);
    assert_eq!(state.app_hash, chain[SYNCED].block.header.app_hash);
}

#[tokio::test(flavor = "multi_thread")]
async fn serves_a_go_node() {
    let Node {
        store,
        executor,
        mut state,
        _dir,
    } = node();
    for Recorded { block, seen, .. } in recorded() {
        let id = seen.block_id.clone();
        store
            .save_block(&block, &block.part_set(), &seen.into(), false)
            .unwrap();
        state = executor.apply(&state, id, Arc::new(block)).unwrap();
    }
    let (switch, addr, events) = start(vec![]).await;
    let running = tokio::spawn(follow(
        events,
        switch.clone(),
        store,
        executor,
        state,
        Arc::default(),
    ));

    let (addr, until) = (addr.to_string(), SYNCED.to_string());
    let mut go = start_go(&["-dial", &addr, "-until", &until]).await;
    let chain = recorded();
    let mut want: Vec<_> =
        chain[..SYNCED].iter().map(|r| r.block.hash()).collect();
    want.push(chain[SYNCED].block.header.app_hash.clone());
    for want in want {
        let line = timeout(Duration::from_secs(40), go.lines.next_line()).await;
        let line = line
            .unwrap()
            .unwrap()
            .expect("gosync failed, see its output");
        assert_eq!(line, hex::encode_upper(&want));
    }
    switch.stop().await;
    running.await.unwrap().unwrap();
}
