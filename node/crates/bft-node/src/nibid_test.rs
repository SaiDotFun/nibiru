//! This node with Nibiru's own application, from a snapshot of Go validators that
//! run it too. Needs a `nibid` binary and Foundry's `cast`:
//!
//! ```sh
//! NIBID=/path/to/nibid cargo test -p nibiru-bft-node nibid -- --ignored
//! ```

use std::collections::hash_map::RandomState;
use std::fs::{self, File};
use std::hash::BuildHasher;
use std::io::{Read, Write};
use std::net::{TcpListener, TcpStream};
use std::path::{Path, PathBuf};
use std::process::{Child, Command, Output};
use std::time::{Duration, Instant};

use nibiru_bft_state::{SocketClient, Store};
use serde_json::Value;

use crate::node_test::start;
use crate::statesync::Settings;
use crate::{Config, Role};

const CHAIN: &str = "nibiru-localnet-3";
const SNAPSHOT_INTERVAL: i64 = 20;
const PATIENCE: Duration = Duration::from_secs(180);
/// The first test account of Foundry, known to everyone.
const EVM_ADDRESS: &str = "f39fd6e51aad88f6f4ce6ab8827279cfffb92266";
const EVM_KEY: &str =
    "0xac0974bec39a17e36ba4a6b4d238ff944bacb478cbed5efcae784d7bf4f2ff80";

/// A `nibid` that stops with the test.
struct Process {
    child: Child,
    log: PathBuf,
}

impl Process {
    fn start(home: &Path, args: &[&str]) -> Self {
        let log = home.join("nibid.log");
        let out = File::create(&log).unwrap();
        let child = nibid(home, &["start", "--rpc.pprof_laddr="])
            .args(args)
            .stdout(out.try_clone().unwrap())
            .stderr(out)
            .spawn()
            .unwrap();
        Self { child, log }
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        // Once it has ended, its number may belong to another process.
        if matches!(self.child.try_wait(), Ok(None)) {
            let pid = self.child.id().to_string();
            let _ = Command::new("kill").arg(pid).status();
            let _ = self.child.wait();
        }
        if std::thread::panicking() {
            let log = fs::read(&self.log).unwrap_or_default();
            let log = String::from_utf8_lossy(&log);
            eprintln!("== {}\n{log}", self.log.display());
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
    fn start(dir: &Path) -> Self {
        let homes = ["val0", "val1"].map(|name| dir.join(name));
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
        // The genesis file is not valid without it.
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

    /// Sends a transaction with `nibid tx` and waits until it is in a block. It
    /// must succeed.
    async fn submit(&self, args: &[&str]) {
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

    /// A home for this node, which is not a validator, and its application.
    fn follower(&self, home: &Path) -> Config {
        init(home);
        let genesis = "config/genesis.json";
        fs::copy(self.home.join(genesis), home.join(genesis)).unwrap();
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
    let app = Process::start(
        &config.home,
        &["--with-tendermint=false", "--address", address],
    );
    wait("nibid", || SocketClient::connect(address).is_ok()).await;
    app
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "needs nibid and cast"]
async fn restores_a_snapshot_of_nibid_and_follows_it() {
    tracing_subscriber::fmt().with_test_writer().try_init().ok();
    let dir = tempfile::tempdir().unwrap();
    let net = Validators::start(dir.path());
    net.reach(2).await;
    net.send_transactions().await;
    // The next snapshot has what these wrote. The light client needs two more
    // blocks.
    let snapshot = (net.height() / SNAPSHOT_INTERVAL + 1) * SNAPSHOT_INTERVAL;
    net.reach(snapshot + 2).await;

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
    let height = net.height() + 2;
    wait(&format!("block {height}"), || {
        let state = node.store.state().unwrap();
        state.is_some_and(|state| state.last_block_height >= height)
    })
    .await;
    let store = node.store.clone();
    node.stop().await.unwrap();

    let base = store.base().unwrap();
    assert!(base > snapshot, "ran the blocks from {base}");
    assert_eq!(base % SNAPSHOT_INTERVAL, 1, "first block after a snapshot");
    let transactions = net.compare(&store, base).await;
    assert!(transactions >= 3, "{transactions} transactions");
}
