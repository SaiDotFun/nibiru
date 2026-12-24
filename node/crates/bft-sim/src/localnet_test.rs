//! Two Go and two Rust validators, each in its own process, while connections
//! break and nodes are killed. Needs `go`.
//!
//! ```text
//! cargo test -p nibiru-bft-sim -- --ignored two_go_and_two_rust
//! ```
//!
//! `LOCALNET_SEED` picks the faults. They come at the same times in each run,
//! but the nodes run in real time, so a seed does not replay exactly. The homes
//! and logs stay in `node/target/localnet-SEED`.

use std::collections::BTreeMap;
use std::fs::{self, File};
use std::io::{self, Read, Write};
use std::net::SocketAddr;
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Stdio};
use std::sync::Arc;
use std::time::{Duration, Instant};

use nibiru_bft_node::{Config, Node, Role};
use nibiru_bft_state::{SocketClient, Store};
use nibiru_bft_types::BlockId;
use nibiru_bft_wal::{Error, Message, Record, Wal};
use serde_json::Value;
use tokio::io::{AsyncReadExt, AsyncWriteExt};
use tokio::net::{TcpListener, TcpStream};
use tokio::sync::watch;
use tokio::time::sleep;

use crate::net::Millis;
use crate::rng::Rng;

const NODES: usize = 4;
/// The other two run Rust.
const GO: [usize; 2] = [0, 2];
/// The first node dials the second one.
const LINKS: [(usize, usize); 6] =
    [(0, 1), (0, 2), (0, 3), (1, 2), (1, 3), (2, 3)];
const FAULTS_FOR: Millis = 45_000;
/// Go dials a lost peer only every 5 to 8 seconds.
const HEALED_WITHIN: Duration = Duration::from_secs(120);
const NODE_HOME: &str = "LOCALNET_NODE_HOME";

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum State {
    Open,
    /// Connections stay up, but nothing gets through.
    Frozen,
    /// Connections break, and new ones too.
    Cut,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
enum Fault {
    Kill(usize),
    Restart(usize),
    /// Of the link with this index.
    Link(usize, State),
}

/// Each node and link has its own faults, so several can overlap. All of them
/// are over at the end.
fn faults(seed: u64) -> Vec<(Millis, Fault)> {
    let mut rng = Rng::new(seed);
    let mut all = Vec::new();
    for target in 0..NODES + LINKS.len() {
        let mut at = rng.range(1_000, 15_000);
        while at < FAULTS_FOR {
            let end = (at + rng.range(100, 7_000)).min(FAULTS_FOR);
            let (fault, over) = match target.checked_sub(NODES) {
                None => (Fault::Kill(target), Fault::Restart(target)),
                Some(link) => {
                    let state = [State::Frozen, State::Cut][rng.index(2)];
                    (Fault::Link(link, state), Fault::Link(link, State::Open))
                }
            };
            all.extend([(at, fault), (end, over)]);
            at = end + rng.range(4_000, 20_000);
        }
    }
    all.sort_by_key(|(at, _)| *at);
    all
}

#[test]
fn every_fault_ends() {
    for seed in 0..100 {
        let mut broken = BTreeMap::new();
        for (at, fault) in faults(seed) {
            assert!(at <= FAULTS_FOR);
            match fault {
                Fault::Kill(n) => assert!(broken.insert(n, at).is_none()),
                Fault::Restart(n) => assert!(broken.remove(&n).is_some()),
                Fault::Link(l, State::Open) => {
                    assert!(broken.remove(&(NODES + l)).is_some())
                }
                Fault::Link(l, _) => {
                    assert!(broken.insert(NODES + l, at).is_none())
                }
            }
        }
        assert!(broken.is_empty(), "seed {seed}: {broken:?}");
    }
}

async fn forward(
    listener: TcpListener,
    to: SocketAddr,
    state: watch::Receiver<State>,
) {
    while let Ok((from, _)) = listener.accept().await {
        let mut state = state.clone();
        tokio::spawn(async move {
            if *state.borrow() == State::Cut {
                return;
            }
            let Ok(to) = TcpStream::connect(to).await else {
                return;
            };
            let (from_read, from_write) = from.into_split();
            let (to_read, to_write) = to.into_split();
            // When one ends, both connections close.
            tokio::select! {
                _ = copy(from_read, to_write, state.clone()) => {}
                _ = copy(to_read, from_write, state.clone()) => {}
                _ = state.wait_for(|s| *s == State::Cut) => {}
            }
        });
    }
}

async fn copy(
    mut from: impl AsyncReadExt + Unpin,
    mut to: impl AsyncWriteExt + Unpin,
    mut state: watch::Receiver<State>,
) -> io::Result<()> {
    let mut buffer = vec![0; 16 << 10];
    loop {
        let size = from.read(&mut buffer).await?;
        if size == 0 {
            return Ok(());
        }
        let _ = state.wait_for(|s| *s != State::Frozen).await;
        to.write_all(&buffer[..size]).await?;
    }
}

/// Killed when dropped.
struct Process {
    child: Child,
    log: PathBuf,
}

impl Process {
    fn start(command: &mut Command, log: PathBuf) -> Self {
        let file = File::options().create(true).append(true).open(&log);
        let file = file.unwrap();
        let child = command
            // Closes when the test ends in any way, and then so do they.
            .stdin(Stdio::piped())
            .stdout(file.try_clone().unwrap())
            .stderr(file)
            .spawn()
            .unwrap();
        Self { child, log }
    }

    fn check(&mut self) {
        if let Some(status) = self.child.try_wait().unwrap() {
            panic!("{status}, see {}", self.log.display());
        }
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        let _ = self.child.kill();
        let _ = self.child.wait();
    }
}

struct Localnet {
    dir: PathBuf,
    go: PathBuf,
    rpc: Vec<SocketAddr>,
    links: Vec<watch::Sender<State>>,
    nodes: Vec<Option<Process>>,
    _apps: Vec<Process>,
}

impl Localnet {
    async fn start(dir: PathBuf) -> Self {
        let _ = fs::remove_dir_all(&dir);
        fs::create_dir_all(&dir).unwrap();
        let go = dir.join("localnet");
        let built = Command::new("go")
            .args(["build", "-o"])
            .arg(&go)
            .arg("./node/crates/bft-sim/testdata/localnet")
            .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
            .status()
            .expect("go is installed");
        assert!(built.success());

        let free = || {
            let listener = std::net::TcpListener::bind("127.0.0.1:0").unwrap();
            let addr = listener.local_addr().unwrap();
            (listener, addr)
        };
        // Held together, so that all of them are different.
        let (held, addrs): (Vec<_>, Vec<_>) =
            (0..2 * NODES).map(|_| free()).unzip();
        let (p2p, rpc) = addrs.split_at(NODES);
        let mut links = Vec::new();
        let mut link_addrs = Vec::new();
        for (_, to) in LINKS {
            let listener = TcpListener::bind("127.0.0.1:0").await.unwrap();
            link_addrs.push(listener.local_addr().unwrap());
            let (sender, state) = watch::channel(State::Open);
            tokio::spawn(forward(listener, p2p[to], state));
            links.push(sender);
        }
        let init = Command::new(&go)
            .arg("init")
            .arg(&dir)
            .args(addrs.iter().chain(&link_addrs).map(SocketAddr::to_string))
            .status()
            .unwrap();
        assert!(init.success());
        drop(held);

        let mut apps = Vec::new();
        for n in (0..NODES).filter(|n| !GO.contains(n)) {
            let home = dir.join(n.to_string());
            apps.push(Process::start(
                Command::new(&go).arg("app").arg(&home),
                dir.join(format!("app-{n}.log")),
            ));
            let start = Instant::now();
            while !home.join("app.sock").exists() {
                assert!(start.elapsed() < Duration::from_secs(20));
                sleep(Duration::from_millis(20)).await;
            }
        }
        let mut net = Self {
            rpc: rpc.to_vec(),
            dir,
            go,
            links,
            nodes: (0..NODES).map(|_| None).collect(),
            _apps: apps,
        };
        (0..NODES).for_each(|n| net.start_node(n));
        net
    }

    fn home(&self, n: usize) -> PathBuf {
        self.dir.join(n.to_string())
    }

    fn start_node(&mut self, n: usize) {
        let home = self.home(n);
        let mut command;
        if GO.contains(&n) {
            command = Command::new(&self.go);
            command.arg("node").arg(home);
        } else {
            command = Command::new(std::env::current_exe().unwrap());
            command
                .args(["--exact", "localnet_test::rust_node", "--nocapture"])
                .env(NODE_HOME, home);
        }
        let log = self.dir.join(format!("node-{n}.log"));
        self.nodes[n] = Some(Process::start(&mut command, log));
    }

    fn apply(&mut self, fault: Fault) {
        match fault {
            Fault::Kill(n) => self.nodes[n] = None,
            Fault::Restart(n) => self.start_node(n),
            Fault::Link(link, state) => {
                self.links[link].send_replace(state);
            }
        }
    }

    /// Fails if a node ended by itself.
    fn check(&mut self) {
        self.nodes.iter_mut().flatten().for_each(Process::check);
    }

    /// `None` while the node does not answer.
    fn get(&self, n: usize, path: &str) -> Option<Value> {
        let wait = Duration::from_secs(5);
        let mut stream =
            std::net::TcpStream::connect_timeout(&self.rpc[n], wait).ok()?;
        stream.set_read_timeout(Some(wait)).ok()?;
        write!(stream, "GET /{path} HTTP/1.0\r\nHost: localnet\r\n\r\n").ok()?;
        let mut reply = String::new();
        stream.read_to_string(&mut reply).ok()?;
        let (_, body) = reply.split_once("\r\n\r\n")?;
        let result = serde_json::from_str::<Value>(body).ok()?["result"].take();
        (!result.is_null()).then_some(result)
    }

    /// The last block of a Go node, 0 while it does not answer.
    fn height(&self, n: usize) -> i64 {
        self.get(n, "status")
            .and_then(|status| {
                let height = &status["sync_info"]["latest_block_height"];
                height.as_str()?.parse().ok()
            })
            .unwrap_or(0)
    }

    fn highest(&self) -> i64 {
        GO.map(|n| self.height(n)).into_iter().max().unwrap_or(0)
    }

    async fn until(&mut self, what: &str, done: impl Fn(&Self) -> bool) {
        let start = Instant::now();
        while !done(self) {
            self.check();
            assert!(
                start.elapsed() < HEALED_WITHIN,
                "not {what}: Go is at {:?}, logs in {}",
                GO.map(|n| self.height(n)),
                self.dir.display()
            );
            sleep(Duration::from_millis(200)).await;
        }
    }

    /// Whether every validator signed one of the commits in `heights`.
    fn all_signed(&self, heights: std::ops::Range<i64>) -> bool {
        let mut missing: Vec<_> =
            (0..NODES).map(|n| address(&self.home(n))).collect();
        for height in heights {
            let Some(reply) =
                self.get(GO[0], &format!("commit?height={height}"))
            else {
                return false;
            };
            let all = &reply["signed_header"]["commit"]["signatures"];
            for signature in all.as_array().into_iter().flatten() {
                if signature["block_id_flag"] == 2 {
                    missing.retain(|m| signature["validator_address"] != **m);
                }
            }
        }
        missing.is_empty()
    }
}

fn address(home: &Path) -> String {
    let key = fs::read(home.join("config/priv_validator_key.json")).unwrap();
    let key: Value = serde_json::from_slice(&key).unwrap();
    key["address"].as_str().unwrap().to_owned()
}

/// Not a test: the process of a Rust validator, when the test below starts it.
#[test]
fn rust_node() {
    let Some(home) = std::env::var_os(NODE_HOME) else {
        return;
    };
    std::thread::spawn(|| {
        let _ = io::copy(&mut io::stdin(), &mut io::sink());
        std::process::exit(0);
    });
    tracing_subscriber::fmt()
        .with_ansi(false)
        .with_writer(io::stderr)
        .init();
    let runtime = tokio::runtime::Runtime::new().unwrap();
    runtime.block_on(async {
        let config = Config::load(Path::new(&home)).unwrap();
        let app = SocketClient::connect(&config.base.proxy_app).unwrap();
        let node = Node::start(&config, Arc::new(app), Role::Validator);
        node.await.unwrap().wait().await.unwrap();
        panic!("the node ended");
    });
}

/// Every vote and proposal in the logs of all nodes. A node logs its own before
/// it sends them, and those of others when they come in.
#[derive(Default)]
struct Signed(BTreeMap<(String, i64, i32, String), BlockId>);

impl Signed {
    /// Returns how many different ones the node signed itself, and how many
    /// records could not be read.
    fn read(&mut self, home: &Path) -> (usize, usize) {
        let me = address(home);
        let mut damaged = 0;
        let mut log = Wal::open(home.join("data/cs.wal/wal"))
            .unwrap()
            .after_end_height(0)
            .unwrap()
            .expect("the log goes back to the first height");
        loop {
            let entry = match log.next_entry() {
                Ok(Some(entry)) => entry,
                Ok(None) => break,
                // Cut off when the node was killed.
                Err(Error::Corrupted(_)) => {
                    damaged += 1;
                    continue;
                }
                Err(error) => panic!("{}: {error}", home.display()),
            };
            let Record::Message { message, peer } = entry.record else {
                continue;
            };
            let (signer, height, round, step, id) = match message {
                Message::Vote(v) => (
                    hex::encode_upper(&v.validator_address),
                    v.height,
                    v.round,
                    format!("{:?}", v.vote_type),
                    v.block_id,
                ),
                // Does not say whose it is.
                Message::Proposal(p) if peer.is_empty() => (
                    me.clone(),
                    p.height,
                    p.round,
                    "Proposal".into(),
                    p.block_id,
                ),
                _ => continue,
            };
            self.add((signer, height, round, step), id);
        }
        let own = self.0.keys().filter(|(signer, ..)| *signer == me);
        (own.count(), damaged)
    }

    fn add(&mut self, slot: (String, i64, i32, String), id: BlockId) {
        let first = self.0.entry(slot.clone()).or_insert_with(|| id.clone());
        assert_eq!(*first, id, "signed two different things for {slot:?}");
    }
}

#[test]
#[should_panic(expected = "signed two different things")]
fn finds_double_signing() {
    let mut signed = Signed::default();
    let slot = ("A".to_owned(), 1, 0, "Prevote".to_owned());
    let mut other = BlockId::default();
    signed.add(slot.clone(), other.clone());
    signed.add(slot.clone(), other.clone());
    other.hash = vec![1; 32].into();
    signed.add(slot, other);
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "takes about two minutes and needs go"]
async fn two_go_and_two_rust_validators_survive_faults() {
    let seed = std::env::var("LOCALNET_SEED")
        .map_or(1, |seed| seed.parse().expect("LOCALNET_SEED is a number"));
    let target = concat!(env!("CARGO_MANIFEST_DIR"), "/../../target");
    let dir = fs::canonicalize(target)
        .unwrap()
        .join(format!("localnet-{seed}"));
    let mut net = Localnet::start(dir).await;
    // Without this, a network that never worked looks like a fault's doing.
    net.until("started", |net| {
        let height = net.highest();
        height > 3 && net.all_signed(2..height)
    })
    .await;

    let before = net.highest();
    let start = Instant::now();
    for (at, fault) in faults(seed) {
        let at = Duration::from_millis(at);
        sleep(at.saturating_sub(start.elapsed())).await;
        net.check();
        println!("{:>6.1} s {fault:?}", start.elapsed().as_secs_f32());
        net.apply(fault);
    }
    // No node may have missed the healing, so both Go nodes must answer.
    net.until("answering", |net| GO.iter().all(|n| net.height(*n) > 0))
        .await;
    let healed = net.highest();
    println!("height {before} before the faults, {healed} after them");
    let goal = healed + 10;
    net.until("going on", |net| {
        GO.iter().all(|n| net.height(*n) > goal)
            && net.all_signed(healed + 1..net.height(GO[0]))
    })
    .await;

    // One chain, and no block with evidence of double signing.
    let last = GO.map(|n| net.height(n)).into_iter().min().unwrap();
    let mut hashes = Vec::new();
    for height in 1..=last {
        let block = |n| net.get(n, &format!("block?height={height}")).unwrap();
        let (first, second) = (block(GO[0]), block(GO[1]));
        assert_eq!(first["block_id"], second["block_id"], "block {height}");
        let evidence = &first["block"]["evidence"]["evidence"];
        assert!(
            evidence.as_array().is_none_or(Vec::is_empty),
            "evidence in block {height}: {evidence}"
        );
        hashes.push(first["block_id"]["hash"].as_str().unwrap().to_owned());
    }
    net.check();
    (0..NODES).for_each(|n| net.apply(Fault::Kill(n)));
    for n in (0..NODES).filter(|n| !GO.contains(n)) {
        let config = Config::load(&net.home(n)).unwrap();
        let store = Store::open(&config.database()).unwrap();
        let height = store.height().unwrap();
        assert!(height > healed, "node {n} stopped at {height}");
        for (height, hash) in (1..=height).zip(&hashes) {
            let id = store.meta(height).unwrap().unwrap().block_id;
            assert_eq!(hex::encode_upper(&id.hash), *hash, "block {height}");
        }
    }

    let mut signed = Signed::default();
    for n in 0..NODES {
        let (own, damaged) = signed.read(&net.home(n));
        println!("node {n}: signed {own}, {damaged} damaged records");
        assert!(own > 0);
    }
}
