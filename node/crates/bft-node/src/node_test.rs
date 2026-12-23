use std::io::{BufRead, BufReader, Read, Write};
use std::net::TcpStream;
use std::process::{Child, ChildStdout, Command, Stdio};
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft_state::SocketClient;
use serde_json::Value;

use crate::{Config, Node, Role};

/// The Go validators of `testdata/localnet`. They stop when this is dropped,
/// because their standard input closes.
pub(crate) struct Localnet {
    process: Child,
    pub(crate) rpc: String,
    _stdout: BufReader<ChildStdout>,
}

impl Localnet {
    pub(crate) fn start(home: &std::path::Path, args: &[&str]) -> Self {
        let mut process = Command::new("go")
            .args(["run", "./node/crates/bft-node/testdata/localnet"])
            .arg(home)
            .args(args)
            .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
            .stdin(Stdio::piped())
            .stdout(Stdio::piped())
            .spawn()
            .expect("go is installed");
        let mut stdout = BufReader::new(process.stdout.take().unwrap());
        let mut line = String::new();
        stdout.read_line(&mut line).unwrap();
        let rpc = line
            .trim()
            .strip_prefix("ready ")
            .expect("localnet starts")
            .into();
        Self {
            process,
            rpc,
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
