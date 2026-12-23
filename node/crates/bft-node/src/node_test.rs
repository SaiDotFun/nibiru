use std::io::{BufRead, BufReader, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::process::{Child, ChildStdout, Command, Stdio};
use std::sync::atomic::{AtomicU32, Ordering};
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft::Signer;
use nibiru_bft_state::SocketClient;
use nibiru_bft_types::proto::abci::*;
use nibiru_bft_types::Bytes;
use nibiru_bft_wal::FileSigner;
use nibiru_node_abci::Application;
use nibiru_node_types::{Error as AppError, Result as AppResult};
use serde_json::Value;

use crate::{Config, Node, Role};

/// The first of 20 ports that no other test of this process uses. They are below
/// those that systems give to outgoing connections. The process number makes it
/// unlikely that two test runs at the same time get the same ones.
pub(crate) fn ports() -> u16 {
    static BLOCKS: AtomicU32 = AtomicU32::new(0);
    let block = BLOCKS.fetch_add(1, Ordering::Relaxed);
    let block = std::process::id().wrapping_add(block) % 1000;
    10_000 + block as u16 * 20
}

/// The Go validators of `testdata/localnet`. They stop when this is dropped,
/// because their standard input closes.
pub(crate) struct Localnet {
    process: Child,
    pub(crate) rpc: String,
    /// Where the first Go node serves its metrics.
    pub(crate) metrics: String,
    _stdout: BufReader<ChildStdout>,
}

impl Localnet {
    pub(crate) fn start(home: &std::path::Path, args: &[&str]) -> Self {
        let mut process = Command::new("go")
            .args(["run", "./node/crates/bft-node/testdata/localnet"])
            .arg(home)
            .arg(ports().to_string())
            .args(args)
            .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .expect("go is installed");
        let mut stdout = BufReader::new(process.stdout.take().unwrap());
        let mut line = String::new();
        stdout.read_line(&mut line).unwrap();
        let (rpc, metrics) = line
            .trim()
            .strip_prefix("ready ")
            .and_then(|addrs| addrs.split_once(' '))
            .expect("localnet starts");
        let (rpc, metrics) = (rpc.into(), metrics.into());
        Self {
            process,
            rpc,
            metrics,
            _stdout: stdout,
        }
    }

    pub(crate) fn get(&self, path: &str) -> Value {
        let mut stream = TcpStream::connect(&self.rpc).unwrap();
        write!(stream, "GET /{path} HTTP/1.0\r\nHost: localnet\r\n\r\n")
            .unwrap();
        let mut reply = String::new();
        stream.read_to_string(&mut reply).unwrap();
        let (_, body) = reply.split_once("\r\n\r\n").unwrap();
        serde_json::from_str::<Value>(body).unwrap()["result"].take()
    }

    pub(crate) async fn reach(&self, height: i64) {
        let start = Instant::now();
        while self.height() < height {
            assert!(
                start.elapsed() < Duration::from_secs(60),
                "Go is stuck at {} of {height}",
                self.height()
            );
            tokio::time::sleep(Duration::from_millis(100)).await;
        }
    }

    pub(crate) fn height(&self) -> i64 {
        let status = self.get("status");
        let height = &status["sync_info"]["latest_block_height"];
        height.as_str().unwrap().parse().unwrap()
    }
}

impl Drop for Localnet {
    fn drop(&mut self) {
        drop(self.process.stdin.take());
        let _ = self.process.wait();
    }
}

pub(crate) async fn start(config: &Config, role: Role) -> Node {
    let app = SocketClient::connect(&config.base.proxy_app).unwrap();
    Node::start(config, Arc::new(app), role).await.unwrap()
}

pub(crate) async fn reach(net: &Localnet, node: &Node, height: i64) {
    let start = Instant::now();
    while node.store.state().unwrap().unwrap().last_block_height < height {
        assert!(
            start.elapsed() < Duration::from_secs(60),
            "stuck at {} of {height}, Go at {}, {} peers",
            node.store.height().unwrap(),
            net.height(),
            node.switch.peers().len()
        );
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

/// Follows a Go localnet, restarts, and follows it again. Every block and
/// every application hash must be the one that the Go nodes have.
#[tokio::test(flavor = "multi_thread")]
async fn follows_a_go_localnet() {
    // If the follower stops, its log has to say why.
    tracing_subscriber::fmt()
        .with_max_level(tracing_subscriber::filter::LevelFilter::DEBUG)
        .with_test_writer()
        .try_init()
        .ok();
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &[]);
    let config = Config::load(home.path()).unwrap();

    // Without this, a network that makes no blocks looks like our fault.
    net.reach(2).await;
    // It also goes on without a peer whose name nobody knows.
    let mut config = config;
    let unknown = format!("{}@no-such-host.invalid:26656", "00".repeat(20));
    config.p2p.persistent_peers =
        format!("{unknown},{}", config.p2p.persistent_peers);
    let node = start(&config, Role::Follower).await;
    let first = net.height() + 5;
    reach(&net, &node, first).await;
    node.stop().await.unwrap();

    // The network moves on, so this start has blocks to catch up with.
    net.reach(first + 10).await;
    let node = start(&config, Role::Follower).await;
    let last = net.height() + 5;
    reach(&net, &node, last).await;
    let store = node.store.clone();
    node.stop().await.unwrap();

    let mut several_parts = 0;
    for height in 1..=last {
        let go = net.get(&format!("block?height={height}"));
        let meta = store.meta(height).unwrap().unwrap();
        let hex = |bytes: &[u8]| hex::encode_upper(bytes);
        assert_eq!(
            go["block_id"]["hash"],
            hex(&meta.block_id.hash),
            "block {height}"
        );
        assert_eq!(
            go["block_id"]["parts"]["hash"],
            hex(&meta.block_id.parts.hash)
        );
        assert_eq!(
            go["block"]["header"]["app_hash"],
            hex(&meta.header.app_hash)
        );
        several_parts += i32::from(meta.block_id.parts.total > 1);
    }
    // The hash after the last block is in the header of the next one.
    let state = store.state().unwrap().unwrap();
    let next = state.last_block_height + 1;
    net.reach(next).await;
    let go = net.get(&format!("block?height={next}"));
    assert_eq!(
        go["block"]["header"]["app_hash"],
        hex::encode_upper(&state.app_hash)
    );
    assert!(several_parts > 0, "no block had more than one part");
}

/// Fails at block 5, as if its process had gone.
struct Failing(SocketClient);

impl Application for Failing {
    fn info(&self, request: RequestInfo) -> AppResult<ResponseInfo> {
        self.0.info(request)
    }
    fn query(&self, request: RequestQuery) -> AppResult<ResponseQuery> {
        self.0.query(request)
    }
    fn check_tx(&self, request: RequestCheckTx) -> AppResult<ResponseCheckTx> {
        self.0.check_tx(request)
    }
    fn init_chain(
        &self,
        request: RequestInitChain,
    ) -> AppResult<ResponseInitChain> {
        self.0.init_chain(request)
    }
    fn finalize_block(
        &self,
        request: RequestFinalizeBlock,
    ) -> AppResult<ResponseFinalizeBlock> {
        if request.height == 5 {
            return Err(AppError::Store("the application is gone".into()));
        }
        self.0.finalize_block(request)
    }
    fn commit(&self, request: RequestCommit) -> AppResult<ResponseCommit> {
        self.0.commit(request)
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn ends_when_the_application_fails() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &[]);
    let config = Config::load(home.path()).unwrap();
    let app = SocketClient::connect(&config.base.proxy_app).unwrap();
    let app = Arc::new(Failing(app));
    let mut node = Node::start(&config, app, Role::Follower).await.unwrap();
    let addr = config.listen().unwrap().unwrap();
    assert!(TcpListener::bind(addr).is_err(), "the node listens");
    net.reach(6).await;

    let ended = tokio::time::timeout(Duration::from_secs(60), node.wait());
    let reason = ended.await.expect("ends").unwrap_err().to_string();
    assert!(reason.contains("the application is gone"), "{reason}");
    assert!(node.switch.peers().is_empty());
    TcpListener::bind(addr).expect("nobody listens any more");
    let store = node.store.clone();
    // Its error was returned already.
    let stopped = tokio::time::timeout(Duration::from_secs(10), node.stop());
    stopped.await.expect("stops").unwrap();
    assert_eq!(store.state().unwrap().unwrap().last_block_height, 4);
}

/// A transaction given to this node gets into a block that a Go validator
/// proposes, and one given to a Go validator gets into a block that this node
/// proposes.
#[tokio::test(flavor = "multi_thread")]
async fn exchanges_transactions_with_go() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator"]);
    let config = Config::load(home.path()).unwrap();
    let node = start(&config, Role::Validator).await;
    let pool = node.txs.clone();
    let me = FileSigner::load(
        &home.path().join(&config.base.priv_validator_key_file),
        &home.path().join(&config.base.priv_validator_state_file),
    )
    .unwrap()
    .public_key()
    .unwrap()
    .address();

    let (mut sent, mut received) = (false, false);
    let mut height = 1;
    let begin = Instant::now();
    while !(sent && received) {
        assert!(
            begin.elapsed() < Duration::from_secs(60),
            "at {height}: sent {sent}, received {received}"
        );
        reach(&net, &node, height).await;
        let block = node.store.block(height).unwrap().unwrap();
        let ours = block.header.proposer_address[..] == me[..];
        let given_here = |tx: &Bytes| tx.starts_with(b"ours");
        sent |= !ours && block.txs.iter().any(given_here);
        received |= ours && !block.txs.iter().all(given_here);

        let (pool, tx) = (pool.clone(), format!("ours{height}=1"));
        let answer =
            tokio::task::spawn_blocking(move || pool.check_tx(tx.into(), None));
        assert_eq!(answer.await.unwrap().unwrap().code, 0);
        height += 1;
    }
    node.stop().await.unwrap();
}

/// A transaction given to a follower reaches the validators, and leaves the
/// follower's pool with the block that has it.
#[tokio::test(flavor = "multi_thread")]
async fn a_follower_passes_transactions_to_validators() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &[]);
    let config = Config::load(home.path()).unwrap();
    let node = start(&config, Role::Follower).await;
    reach(&net, &node, 2).await;

    let pool = node.txs.clone();
    let answer = tokio::task::spawn_blocking(move || {
        pool.check_tx("follower=1".into(), None)
    });
    assert_eq!(answer.await.unwrap().unwrap().code, 0);

    let query = format!("abci_query?data=0x{}", hex::encode("follower"));
    let begin = Instant::now();
    while net.get(&query)["response"]["value"].is_null() || node.txs.size().0 > 0
    {
        assert!(
            begin.elapsed() < Duration::from_secs(60),
            "Go says {}, {} transactions wait here",
            net.get(&query),
            node.txs.size().0
        );
        tokio::time::sleep(Duration::from_millis(100)).await;
    }
    node.stop().await.unwrap();
}
