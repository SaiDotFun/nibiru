//! A chain of Go validators that run Nibiru's own application, and this node
//! with a `nibid` of its own as the application. Needs that binary and
//! Foundry's `cast`:
//!
//! ```sh
//! NIBID=/path/to/nibid cargo test -p nibiru-bft-node nibid -- --ignored
//! ```

use std::collections::hash_map::{DefaultHasher, RandomState};
use std::fs::{self, File};
use std::hash::{BuildHasher, Hash, Hasher};
use std::io::{ErrorKind, Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Output};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use nibiru_bft_state::{SocketClient, Store};
use nibiru_bft_types::proto::abci::RequestInfo;
use nibiru_node_abci::Application;
use serde_json::{json, Value};

use crate::node_test::start;
use crate::statesync::Settings;
use crate::{Config, Node, Role};

const CHAIN: &str = "nibiru-localnet-3";
const SNAPSHOT_INTERVAL: i64 = 20;
const PATIENCE: Duration = Duration::from_secs(180);
/// The first test account of Foundry, known to everyone.
const EVM_ADDRESS: &str = "f39fd6e51aad88f6f4ce6ab8827279cfffb92266";
const EVM_KEY: &str =
    "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80";

/// Names the home for [`runs_until_it_is_killed`].
const HOME_VARIABLE: &str = "NIBIRU_TEST_FOLLOWER_HOME";
/// Repeats the choices of an earlier run, though not its exact timing.
const SEED_VARIABLE: &str = "NIBIRU_TEST_SEED";

/// A program that stops with the test.
struct Process {
    child: Child,
    log: PathBuf,
    /// Where the output of this start begins in the log.
    begin: usize,
}

impl Process {
    fn start(home: &Path, args: &[&str]) -> Self {
        let mut command = nibid(home, &["start", "--rpc.pprof_laddr="]);
        Self::spawn(command.args(args), home.join("nibid.log"))
    }

    fn spawn(command: &mut Command, log: PathBuf) -> Self {
        let out = File::options()
            .create(true)
            .append(true)
            .open(&log)
            .unwrap();
        let begin = out.metadata().unwrap().len() as usize;
        let child = command
            .stdout(out.try_clone().unwrap())
            .stderr(out)
            .spawn()
            .unwrap();
        Self { child, log, begin }
    }

    /// The follower in `home`, in another process so that it can be killed.
    fn follower(home: &Path) -> Self {
        let mut command = Command::new(std::env::current_exe().unwrap());
        command
            .args(["nibid_test::runs_until_it_is_killed", "--exact"])
            .args(["--ignored", "--nocapture"])
            .env(HOME_VARIABLE, home);
        Self::spawn(&mut command, home.join("node.log"))
    }

    fn signal(&self, name: &str) {
        let pid = self.child.id().to_string();
        let sent = Command::new("kill").args(["-s", name, &pid]).status();
        if !sent.is_ok_and(|status| status.success()) {
            eprintln!("could not send {name} to {pid}");
        }
    }

    /// SIGKILL, which leaves the process no time for anything.
    fn kill(mut self) {
        self.child.kill().unwrap();
        self.child.wait().unwrap();
    }

    fn ended(&mut self) -> bool {
        self.child.try_wait().unwrap().is_some()
    }

    fn output(&self) -> String {
        let log = fs::read(&self.log).unwrap();
        String::from_utf8_lossy(&log[self.begin..]).into()
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        // Once it has ended, its number may belong to another process.
        if !self.ended() {
            self.signal("TERM");
            // A stopped process would not see the first signal.
            self.signal("CONT");
            let _ = self.child.wait();
        }
        if std::thread::panicking() {
            eprintln!("== {}\n{}", self.log.display(), self.output());
        }
    }
}

fn nibid(home: &Path, args: &[&str]) -> Command {
    let path = std::env::var_os("NIBID").expect("NIBID is a nibid binary");
    let mut command = Command::new(path);
    command.args(args).arg("--home").arg(home);
    command
}

fn run(command: &mut Command) -> String {
    let Output {
        status,
        stdout,
        stderr,
    } = command.output().unwrap();
    if !status.success() {
        let [out, err] = [&stdout, &stderr].map(|s| String::from_utf8_lossy(s));
        panic!("{:?}: {status}\n{out}\n{err}", command.get_args());
    }
    String::from_utf8(stdout).unwrap().trim().into()
}

/// Its port is below those that systems give to outgoing connections, so that none
/// of them takes it while no node listens there.
fn free_addr() -> String {
    let mut tries = (0..100).map(|_| {
        let port = 10_000 + RandomState::new().hash_one(()) % 20_000;
        format!("127.0.0.1:{port}")
    });
    tries.find(|addr| TcpListener::bind(addr).is_ok()).unwrap()
}

fn edit(path: &Path, changes: &[(&str, &str)]) {
    let mut text = fs::read_to_string(path).unwrap();
    for (from, to) in changes {
        assert!(text.contains(from), "{from:?} is not in {}", path.display());
        text = text.replacen(from, to, 1);
    }
    fs::write(path, text).unwrap();
}

/// Writes a home whose node finds the others on this machine.
fn init(home: &Path) {
    run(&mut nibid(home, &["init", "test", "--chain-id", CHAIN]));
    edit(
        &home.join("config/config.toml"),
        &[
            // Every build of nibid has this one.
            ("db_backend = \"pebbledb\"", "db_backend = \"goleveldb\""),
            ("addr_book_strict = true", "addr_book_strict = false"),
            ("allow_duplicate_ip = false", "allow_duplicate_ip = true"),
            ("timeout_commit = \"1s\"", "timeout_commit = \"300ms\""),
        ],
    );
}

/// Two Go validators, and the RPC of the first.
struct Validators {
    home: PathBuf,
    peers: String,
    rpc: [String; 2],
    evm_rpc: String,
    _processes: Vec<Process>,
}

impl Validators {
    /// Every validator has the same power. Those in `others` are in the genesis
    /// file, and the caller starts them.
    fn start(dir: &Path, others: &[&str]) -> Self {
        let names = ["val0", "val1"].iter().chain(others);
        let homes: Vec<_> = names.map(|name| dir.join(name)).collect();
        let genesis: Vec<_> = homes
            .iter()
            .map(|h| h.join("config/genesis.json"))
            .collect();
        let keyring = ["--keyring-backend", "test"];
        let mut accounts = vec![];
        for home in &homes {
            init(home);
            run(nibid(home, &["keys", "add", "validator"]).args(keyring));
            accounts.push(run(nibid(
                home,
                &["keys", "show", "validator", "-a"],
            )
            .args(keyring)));
        }
        let evm = run(&mut nibid(&homes[0], &["debug", "addr", EVM_ADDRESS]));
        let evm = evm.lines().find_map(|l| l.strip_prefix("Bech32 Acc:"));
        accounts.push(evm.unwrap().trim().into());
        for account in &accounts {
            let args = ["genesis", "add-genesis-account", account];
            run(nibid(&homes[0], &args).arg("100000000000000unibi"));
        }
        let mut doc: Value =
            serde_json::from_slice(&fs::read(&genesis[0]).unwrap()).unwrap();
        doc["app_state"]["sudo"]["sudoers"]["root"] = accounts[0].clone().into();
        fs::write(&genesis[0], doc.to_string()).unwrap();
        for other in &genesis[1..] {
            fs::copy(&genesis[0], other).unwrap();
        }

        let gentxs = homes[0].join("config/gentx");
        fs::create_dir_all(&gentxs).unwrap();
        for (i, home) in homes.iter().enumerate() {
            let args = ["genesis", "gentx", "validator", "900000000unibi"];
            run(nibid(home, &args)
                .args(keyring)
                .args(["--chain-id", CHAIN, "--output-document"])
                .arg(gentxs.join(format!("{i}.json"))));
        }
        run(&mut nibid(&homes[0], &["genesis", "collect-gentxs"]));
        for other in &genesis[1..] {
            fs::copy(&genesis[0], other).unwrap();
        }

        let p2p = [free_addr(), free_addr()];
        let rpc = [free_addr(), free_addr()];
        let (evm_rpc, evm_ws) = (free_addr(), free_addr());
        let peers: Vec<_> = homes
            .iter()
            .zip(&p2p)
            .map(|(home, addr)| {
                let id = run(&mut nibid(home, &["tendermint", "show-node-id"]));
                format!("{id}@{addr}")
            })
            .collect();
        let peers = peers.join(",");
        let interval = SNAPSHOT_INTERVAL.to_string();
        let processes = (0..2).map(|i| {
            let p2p = format!("tcp://{}", p2p[i]);
            let rpc = format!("tcp://{}", rpc[i]);
            let mut args = vec!["--p2p.laddr", &p2p, "--rpc.laddr", &rpc];
            args.extend(["--p2p.persistent_peers", &peers]);
            args.extend(["--state-sync.snapshot-interval", &interval]);
            if i == 0 {
                args.extend(["--json-rpc.enable", "--json-rpc.address"]);
                args.extend([&*evm_rpc, "--json-rpc.ws-address", &evm_ws]);
            }
            Process::start(&homes[i], &args)
        });
        let processes = processes.collect();
        Self {
            home: homes[0].clone(),
            peers,
            rpc,
            evm_rpc,
            _processes: processes,
        }
    }

    /// `null` if there is no answer yet, or the answer is an error.
    fn get(&self, path: &str) -> Value {
        let Ok(mut stream) = TcpStream::connect(&self.rpc[0]) else {
            return Value::Null;
        };
        write!(stream, "GET /{path} HTTP/1.0\r\nHost: localnet\r\n\r\n")
            .unwrap();
        let mut reply = String::new();
        stream.read_to_string(&mut reply).unwrap();
        let (_, body) = reply.split_once("\r\n\r\n").unwrap();
        serde_json::from_str::<Value>(body).unwrap()["result"].take()
    }

    fn height(&self) -> i64 {
        let status = self.get("status");
        let height = status["sync_info"]["latest_block_height"].as_str();
        height.map_or(0, |height| height.parse().unwrap())
    }

    async fn reach(&self, height: i64) {
        wait(&format!("block {height} of Go"), || self.height() >= height).await
    }

    /// Sends a transaction with `nibid tx`, and returns its result once it is
    /// in a block. It must succeed.
    async fn submit(&self, args: &[&str]) -> Value {
        let sent = run(nibid(&self.home, &["tx"])
            .args(args)
            .args(["--from", "validator", "--keyring-backend", "test"])
            .args(["--chain-id", CHAIN, "--yes", "--output", "json"])
            .args(["--gas", "auto", "--gas-adjustment", "1.5", "--node"])
            .arg(format!("tcp://{}", self.rpc[0])));
        let sent: Value = serde_json::from_str(&sent).unwrap();
        assert_eq!(sent["code"], 0, "{sent}");
        let path = format!("tx?hash=0x{}", sent["txhash"].as_str().unwrap());
        wait(&format!("{args:?}"), || !self.get(&path).is_null()).await;
        let result = self.get(&path)["tx_result"].take();
        assert_eq!(result["code"], 0, "{result}");
        result
    }

    /// A new Wasm contract that keeps names. Returns its address.
    async fn new_name_service(&self) -> String {
        let code = concat!(
            env!("CARGO_MANIFEST_DIR"),
            "/../../../app/wasmext/wasm_cli_test/testdata/cw_nameservice.wasm"
        );
        let attribute = |result: Value, key: &str| -> String {
            let events = result["events"].as_array().unwrap();
            let mut attributes = events
                .iter()
                .flat_map(|e| e["attributes"].as_array().unwrap());
            let found = attributes.find(|a| a["key"] == key).unwrap();
            found["value"].as_str().unwrap().into()
        };
        // nibid has code of its own from the first block on.
        let stored = self.submit(&["wasm", "store", code]).await;
        let id = attribute(stored, "code_id");
        let new = ["wasm", "instantiate", &id, "{}", "--label", "names"];
        let created = self.submit(&[&new[..], &["--no-admin"]].concat()).await;
        attribute(created, "_contract_address")
    }

    async fn register(&self, name_service: &str, name: &str) {
        let message = json!({"register": {"name": name}}).to_string();
        self.submit(&["wasm", "execute", name_service, &message])
            .await;
    }

    /// A bank transfer, an EVM transfer and a new contract with storage. All
    /// must succeed.
    async fn send_transactions(&self) {
        let to = "nibi1zaavvzxez0elundtn32qnk9lkm8kmcsz44g7xl";
        self.submit(&["bank", "send", "validator", to, "7unibi"])
            .await;

        let transfer = ["0x00000000000000000000000000000000000000aa"];
        // Stores 1 in slot 0, and leaves a contract without code.
        let create = ["--create", "0x6001600055"];
        let value = ["--value", "1ether"];
        for what in [[&value[..], &transfer].concat(), create.into()] {
            let url = format!("http://{}", self.evm_rpc);
            let hash = run(Command::new("cast")
                .args(["send", "--async", "--legacy", "--private-key", EVM_KEY])
                .args(["--rpc-url", &url])
                .args(what));
            // `cast send` can wait for the receipt too, but takes "not yet" for
            // an error.
            let mut receipt = Value::Null;
            wait(&format!("the receipt of {hash}"), || {
                let args = ["rpc", "eth_getTransactionReceipt", &hash];
                let answer = run(Command::new("cast")
                    .args(args)
                    .args(["--rpc-url", &url]));
                receipt = serde_json::from_str(&answer).unwrap();
                !receipt.is_null()
            })
            .await;
            assert_eq!(receipt["status"], "0x1", "{receipt}");
        }
    }

    /// Compares every block, and the hash of the application's state after
    /// each. Returns the number of transactions.
    async fn compare(&self, store: &Store, from: i64) -> usize {
        let state = store.state().unwrap().unwrap();
        let last = state.last_block_height;
        self.reach(last + 1).await;
        let hex = |bytes: &[u8]| hex::encode_upper(bytes);
        let mut transactions = 0;
        for height in from..=last {
            let go = self.get(&format!("block?height={height}"));
            let meta = store.meta(height).unwrap().unwrap();
            assert_eq!(go["block_id"]["hash"], hex(&meta.block_id.hash));
            let app_hash = hex(&meta.header.app_hash);
            assert_eq!(go["block"]["header"]["app_hash"], app_hash, "{height}");
            let txs = go["block"]["data"]["txs"].as_array().unwrap();
            transactions += txs.len();
        }
        // What our own nibid returned for the last block.
        let go = self.get(&format!("block?height={}", last + 1));
        let app_hash = hex(&state.app_hash);
        assert_eq!(go["block"]["header"]["app_hash"], app_hash);
        transactions
    }

    /// A home for a node that is not a validator, with its own application.
    fn follower(&self, home: &Path) -> Config {
        init(home);
        let genesis = "config/genesis.json";
        fs::copy(self.home.join(genesis), home.join(genesis)).unwrap();
        self.configure(home)
    }

    /// Connects the Rust node in `home` to the others and to its application.
    fn configure(&self, home: &Path) -> Config {
        let app = format!("unix://{}", home.join("app.sock").display());
        let app = format!("proxy_app = \"{app}\"");
        let p2p = format!("laddr = \"tcp://{}\"", free_addr());
        let peers = format!("persistent_peers = \"{}\"", self.peers);
        edit(
            &home.join("config/config.toml"),
            &[
                ("proxy_app = \"tcp://127.0.0.1:26658\"", &app),
                ("laddr = \"tcp://0.0.0.0:26656\"", &p2p),
                ("persistent_peers = \"\"", &peers),
            ],
        );
        Config::load(home).unwrap()
    }
}

async fn wait(what: &str, mut done: impl FnMut() -> bool) {
    let start = Instant::now();
    while !done() {
        assert!(start.elapsed() < PATIENCE, "still waiting for {what}");
        tokio::time::sleep(Duration::from_millis(50)).await;
    }
}

async fn start_app(config: &Config) -> Process {
    let address = &config.base.proxy_app;
    // A killed process leaves its socket, and `nibid` does not replace it.
    if let Err(err) = fs::remove_file(config.home.join("app.sock")) {
        assert_eq!(err.kind(), ErrorKind::NotFound, "{err}");
    }
    let app = Process::start(
        &config.home,
        &["--with-tendermint=false", "--address", address],
    );
    wait("nibid", || SocketClient::connect(address).is_ok()).await;
    app
}

async fn follow(net: &Validators, node: &Node, blocks: i64) {
    let height = net.height() + blocks;
    let done = || {
        let state = node.store.state().unwrap();
        state.is_some_and(|state| state.last_block_height >= height)
    };
    wait(&format!("block {height}"), done).await;
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "needs nibid and cast"]
async fn follows_validators_that_run_nibid() {
    tracing_subscriber::fmt().with_test_writer().try_init().ok();
    let dir = tempfile::tempdir().unwrap();
    let net = Validators::start(dir.path(), &[]);
    net.reach(2).await;

    // From genesis.
    let config = net.follower(&dir.path().join("follower"));
    let app = start_app(&config).await;
    let node = start(&config, Role::Follower).await;
    net.send_transactions().await;
    follow(&net, &node, 2).await;
    node.stop().await.unwrap();
    drop(app);

    // Both processes start again, and have blocks to catch up with.
    net.send_transactions().await;
    let app = start_app(&config).await;
    let node = start(&config, Role::Follower).await;
    net.send_transactions().await;
    follow(&net, &node, 2).await;
    let store = node.store.clone();
    node.stop().await.unwrap();
    drop(app);
    let transactions = net.compare(&store, 1).await;
    assert!(transactions >= 9, "{transactions} transactions");

    // Another node, from a snapshot. The light client needs two more blocks.
    net.reach(SNAPSHOT_INTERVAL + 2).await;
    let mut config = net.follower(&dir.path().join("restored"));
    let trusted = net.get("block?height=2")["block_id"]["hash"].take();
    config.statesync = Settings {
        enable: true,
        rpc_servers: net.rpc.join(","),
        trust_height: 2,
        trust_hash: trusted.as_str().unwrap().into(),
        discovery_time: Duration::from_secs(5),
        ..Default::default()
    };
    let _app = start_app(&config).await;
    let node = start(&config, Role::Follower).await;
    net.send_transactions().await;
    follow(&net, &node, 2).await;
    let store = node.store.clone();
    node.stop().await.unwrap();
    let base = store.base().unwrap();
    assert!(base > SNAPSHOT_INTERVAL, "ran the blocks from {base}");
    assert_eq!(base % SNAPSHOT_INTERVAL, 1, "first block after a snapshot");
    let transactions = net.compare(&store, base).await;
    assert!(transactions >= 3, "{transactions} transactions");
}

/// The last block that the application committed.
fn committed(config: &Config) -> i64 {
    let app = SocketClient::connect(&config.base.proxy_app).unwrap();
    app.info(RequestInfo::default()).unwrap().last_block_height
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "the next test starts it in another process"]
async fn runs_until_it_is_killed() {
    let Some(home) = std::env::var_os(HOME_VARIABLE) else {
        return;
    };
    tracing_subscriber::fmt().with_test_writer().try_init().ok();
    let config = Config::load(Path::new(&home)).unwrap();
    let mut node = start(&config, Role::Follower).await;
    panic!("the node ended: {:?}", node.wait().await);
}

/// Kills the node, its application, or both, and starts them again each time.
#[tokio::test(flavor = "multi_thread")]
#[ignore = "needs nibid and cast"]
async fn goes_on_after_it_is_killed_within_a_block() {
    const ROUNDS: u64 = 15;
    let seed = std::env::var(SEED_VARIABLE).map_or_else(
        |_| {
            let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap();
            now.as_nanos() as u64
        },
        |seed| seed.parse().unwrap(),
    );
    println!("repeat these kills with {SEED_VARIABLE}={seed}");
    let dir = tempfile::tempdir().unwrap();
    let net = Validators::start(dir.path(), &[]);
    net.reach(2).await;
    let names = net.new_name_service().await;
    let config = net.follower(&dir.path().join("follower"));

    let mut app = start_app(&config).await;
    let mut node = Process::follower(&config.home);
    let mut unfinished = 0;
    for round in 0..ROUNDS {
        let mut hasher = DefaultHasher::new();
        (seed, round).hash(&mut hasher);
        let random = hasher.finish();
        // The first rounds do each kind once, with a request on its way.
        let within_request = round < 3;
        let kind = if within_request { round } else { random % 3 };
        let (kill_node, kill_app) = (kind != 1, kind != 0);

        let before = committed(&config);
        // The node may refuse to go on with an application that ran a block and
        // did not commit it. Both have to start again then.
        wait("a new block, or the end of the node", || {
            node.ended() || committed(&config) > before
        })
        .await;
        if node.ended() {
            // Only the application tells why.
            let reason = "while a commit is pending";
            let (ours, output) = (node.output(), app.output());
            assert!(output.contains(reason), "{ours}\n{output}");
            unfinished += 1;
            app.kill();
            app = start_app(&config).await;
            node = Process::follower(&config.home);
            wait("a block after both started again", || {
                assert!(!node.ended(), "{}", node.output());
                committed(&config) > before
            })
            .await;
        }

        if within_request {
            // Stopped, the application leaves the node waiting for an answer.
            // With no blocks to catch up with, that is the next block's.
            let height = net.height();
            wait("the last block", || committed(&config) >= height).await;
            app.signal("STOP");
            tokio::time::sleep(Duration::from_secs(2)).await;
        } else {
            let pause = Duration::from_micros((random >> 8) % 400_000);
            tokio::time::sleep(pause).await;
        }
        println!("round {round}: node {kill_node}, application {kill_app}");
        match (kill_node, kill_app) {
            (true, true) => {
                node.kill();
                app.kill();
            }
            (true, false) => {
                node.kill();
                // Does nothing if it was not stopped.
                app.signal("CONT");
                node = Process::follower(&config.home);
                continue;
            }
            _ => {
                app.kill();
                wait("the node to end without it", || node.ended()).await;
            }
        }
        app = start_app(&config).await;
        node = Process::follower(&config.home);
        net.register(&names, &format!("round{round}")).await;
    }
    println!("{unfinished} times a block was left unfinished");
    assert!(unfinished > 0, "no kill between a block and its commit");

    node.kill();
    app.kill();
    let _app = start_app(&config).await;
    let node = start(&config, Role::Follower).await;
    net.send_transactions().await;
    net.register(&names, "last").await;
    follow(&net, &node, 2).await;
    let store = node.store.clone();
    node.stop().await.unwrap();
    let transactions = net.compare(&store, 1).await;
    // Two for the contract, two rounds for certain, and the last four.
    assert!(transactions >= 8, "{transactions} transactions");
}

/// This node has a third of the power, so no block is final without its vote,
/// and it proposes every third one.
#[tokio::test(flavor = "multi_thread")]
#[ignore = "needs nibid and cast"]
async fn validates_with_go_validators_that_run_nibid() {
    tracing_subscriber::fmt().with_test_writer().try_init().ok();
    let dir = tempfile::tempdir().unwrap();
    let net = Validators::start(dir.path(), &["rust"]);
    let config = net.configure(&dir.path().join("rust"));
    let key = config.home.join(&config.base.priv_validator_key_file);
    let key: Value = serde_json::from_slice(&fs::read(key).unwrap()).unwrap();

    for _ in 0..2 {
        let app = start_app(&config).await;
        let node = start(&config, Role::Validator).await;
        let first = node.store.height().unwrap() + 1;
        net.reach(first + 1).await;
        let names = net.new_name_service().await;
        // Until a block of ours has a transaction.
        let mut checked = first;
        let mut proposed = false;
        let mut sent = 0;
        while !proposed {
            assert!(sent < 20, "no block of ours has a transaction");
            net.register(&names, &format!("name{sent}")).await;
            sent += 1;
            while checked < net.height() {
                let block = net.get(&format!("block?height={checked}"));
                let block = &block["block"];
                proposed |= block["header"]["proposer_address"]
                    == key["address"]
                    && block["data"]["txs"] != json!([]);
                // Two different votes of ours would be here.
                assert_eq!(block["evidence"]["evidence"], json!([]));
                checked += 1;
            }
        }
        net.send_transactions().await;
        // The Go nodes can be a block ahead of this one.
        follow(&net, &node, 1).await;
        // The chain needs this node, so compare while it runs.
        let transactions = net.compare(&node.store, 1).await;
        assert!(transactions >= 6, "{transactions} transactions");
        node.stop().await.unwrap();
        drop(app);
    }
}
