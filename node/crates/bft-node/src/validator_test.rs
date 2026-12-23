//! This node as one of four validators, the others being Go nodes. Needs `go`.

use std::collections::{BTreeMap, BTreeSet};
use std::path::{Path, PathBuf};
use std::process::{Child, Command};
use std::time::{Duration, Instant, SystemTime, UNIX_EPOCH};

use nibiru_bft::Signer;
use nibiru_bft_types::{Bytes, PublicKey, VoteType};
use nibiru_bft_wal::{repair, FileSigner, Message, Record, Wal};
use tokio::time::{sleep, timeout};

use crate::node_test::{start, Localnet};
use crate::{Config, Node, Role};

const CHAIN_ID: &str = "bft-localnet";
/// Names the home for [`runs_until_it_is_killed`].
const HOME_VARIABLE: &str = "NIBIRU_TEST_VALIDATOR_HOME";
/// Repeats the kills of an earlier run.
const SEED_VARIABLE: &str = "NIBIRU_TEST_SEED";

/// Shows where a node stopped, if it does.
fn log_to_stderr() {
    let _ = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::DEBUG)
        .with_ansi(false)
        .with_writer(std::io::stderr)
        .try_init();
}

/// The key that the localnet gave this node.
fn public_key(config: &Config) -> PublicKey {
    let base = &config.base;
    FileSigner::load(
        &config.home.join(&base.priv_validator_key_file),
        &config.home.join(&base.priv_validator_state_file),
    )
    .unwrap()
    .public_key()
    .unwrap()
}

/// Waits for a commit after `height` that has the signature of `me`.
async fn signed_after(net: &Localnet, node: &Node, me: &str, after: i64) {
    let mut height = after;
    let search = async {
        loop {
            height += 1;
            // The next block has this one's final commit.
            net.reach(height + 1).await;
            let commit = net.get(&format!("commit?height={height}"));
            let all = &commit["signed_header"]["commit"]["signatures"];
            let ours = all
                .as_array()
                .unwrap()
                .iter()
                .find(|sig| sig["validator_address"] == me);
            if ours.is_some_and(|sig| sig["block_id_flag"] == 2) {
                return;
            }
        }
    };
    if timeout(Duration::from_secs(60), search).await.is_err() {
        panic!(
            "no commit after {after} has our vote: Go is at {}, we are at {}, {} peers",
            net.height(),
            node.store.height().unwrap(),
            node.switch.peers().len()
        );
    }
}

/// Height, round and step of a signature, and the signatures there.
type Signed = BTreeMap<(i64, i32, &'static str), BTreeSet<Bytes>>;

/// The votes and proposals in a consensus log that `key` signed. With
/// `only_own`, those that the node of this log made itself.
fn signed_in(log: &Path, key: &PublicKey, only_own: bool) -> Signed {
    let mut log = Wal::open(log)
        .unwrap()
        .after_end_height(0)
        .unwrap()
        .expect("the log starts at the first height");
    let mut signed = Signed::new();
    while let Some(entry) = log.next_entry().unwrap() {
        let Record::Message { message, peer } = entry.record else {
            continue;
        };
        if only_own && !peer.is_empty() {
            continue;
        }
        let (slot, bytes, signature) = match message {
            Message::Vote(v) => {
                let step = match v.vote_type {
                    VoteType::Prevote => "prevote",
                    VoteType::Precommit => "precommit",
                };
                let bytes = v.sign_bytes(CHAIN_ID);
                ((v.height, v.round, step), bytes, v.signature)
            }
            Message::Proposal(p) => {
                let bytes = p.sign_bytes(CHAIN_ID);
                ((p.height, p.round, "proposal"), bytes, p.signature)
            }
            Message::BlockPart { .. } => continue,
        };
        if key.verify(&bytes, &signature) {
            signed.entry(slot).or_default().insert(signature);
        }
    }
    signed
}

/// Compares what this node logged with what the Go nodes received from anyone.
/// Every signature of `key` must be the only one for its height, round and
/// step, and must be in our log. Returns what our log has. Call it when all
/// nodes have stopped.
fn check_signatures(config: &Config, key: &PublicKey) -> Signed {
    let own_log = config.home.join(&config.consensus.wal_file);
    let own = signed_in(&own_log, key, true);
    let mut all = signed_in(&own_log, key, false);
    let mut heights = BTreeSet::new();
    for node in 0..3 {
        let log = config.home.join(format!("go/{node}/data/cs.wal/wal"));
        assert!(log.exists(), "no log at {}", log.display());
        for (slot, signatures) in signed_in(&log, key, false) {
            let logged = own.get(&slot);
            assert!(
                logged.is_some_and(|own| signatures.is_subset(own)),
                "Go node {node} has a signature for {slot:?} not in our log"
            );
            heights.insert(slot.0);
            all.entry(slot).or_default().extend(signatures);
        }
    }
    for (slot, signatures) in &all {
        assert_eq!(signatures.len(), 1, "signed {slot:?} more than once");
    }
    assert!(
        heights.len() > 3,
        "Go has our signatures only for {heights:?}"
    );
    own
}

/// The Go validators have a quorum, so they go on while this node is stopped
/// and it must catch up first. It votes both times, never for a height that it
/// only synced, and never twice for one height, round and step.
#[tokio::test(flavor = "multi_thread")]
async fn votes_among_go_validators_and_again_after_a_restart() {
    log_to_stderr();
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator"]);
    let config = Config::load(home.path()).unwrap();
    let key = public_key(&config);
    let me = hex::encode_upper(key.address());

    net.reach(5).await;
    let node = start(&config, Role::Validator).await;
    signed_after(&net, &node, &me, 5).await;
    node.stop().await.unwrap();
    let stopped = net.height();
    net.reach(stopped + 10).await;
    let node = start(&config, Role::Validator).await;
    signed_after(&net, &node, &me, stopped + 10).await;
    node.stop().await.unwrap();

    // The Go nodes would have put two different votes into a block.
    for height in 1..=net.height() {
        let block = net.get(&format!("block?height={height}"));
        let evidence = &block["block"]["evidence"]["evidence"];
        assert!(
            evidence.as_array().is_none_or(Vec::is_empty),
            "evidence in block {height}: {evidence}"
        );
    }

    drop(net);
    let signed = check_signatures(&config, &key);
    let heights: BTreeSet<_> = signed.keys().map(|slot| slot.0).collect();
    let synced = (1..5).chain(stopped + 2..stopped + 10);
    for height in synced {
        assert!(!heights.contains(&height), "signed {height}, only synced");
    }
    assert!(heights.iter().any(|height| *height < stopped + 2));
    assert!(heights.iter().any(|height| *height >= stopped + 10));
    let damaged = config.home.join(&config.consensus.wal_file);
    let damaged = damaged.with_extension("CORRUPTED");
    assert!(!damaged.exists(), "a clean stop left a damaged log");
}

/// A validator in its own process, killed when this is dropped.
struct Process(Child);

impl Process {
    fn start(home: &Path) -> Self {
        let child = Command::new(std::env::current_exe().unwrap())
            .args(["validator_test::runs_until_it_is_killed", "--exact"])
            .args(["--ignored", "--nocapture"])
            .env(HOME_VARIABLE, home)
            .spawn()
            .unwrap();
        Self(child)
    }
}

impl Drop for Process {
    fn drop(&mut self) {
        // SIGKILL
        let _ = self.0.kill();
        let _ = self.0.wait();
    }
}

#[tokio::test(flavor = "multi_thread")]
#[ignore = "the next test starts it in another process"]
async fn runs_until_it_is_killed() {
    let Some(home) = std::env::var_os(HOME_VARIABLE).map(PathBuf::from) else {
        return;
    };
    log_to_stderr();
    let config = Config::load(&home).unwrap();
    let mut node = start(&config, Role::Validator).await;
    panic!("the validator ended: {:?}", node.wait().await);
}

/// Height, round and step of the signer's last signature.
fn last_signed(config: &Config) -> (i64, i64, i64) {
    let path = config.home.join(&config.base.priv_validator_state_file);
    let text = std::fs::read(path).unwrap();
    let state: serde_json::Value = serde_json::from_slice(&text).unwrap();
    let height = state["height"].as_str().unwrap().parse().unwrap();
    let number = |name: &str| state[name].as_i64().unwrap();
    (height, number("round"), number("step"))
}

/// SplitMix64.
fn random(state: &mut u64) -> u64 {
    *state = state.wrapping_add(0x9e37_79b9_7f4a_7c15);
    let mut z = *state;
    z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
    z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
    z ^ (z >> 31)
}

/// Prints the seed when a test fails.
struct Seed(u64);

impl Drop for Seed {
    fn drop(&mut self) {
        if std::thread::panicking() {
            eprintln!("repeat these kills with {SEED_VARIABLE}={}", self.0);
        }
    }
}

/// This validator has half of the power, so no height ends without it, and it
/// comes back to the height in which it was killed.
#[tokio::test(flavor = "multi_thread")]
async fn signs_nothing_twice_when_it_is_killed_within_a_height() {
    const KILLS: u32 = 20;
    log_to_stderr();
    let seed = match std::env::var(SEED_VARIABLE) {
        Ok(seed) => seed.parse().unwrap(),
        Err(_) => {
            let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap();
            now.as_nanos() as u64
        }
    };
    let _printed = Seed(seed);
    let mut state = seed;
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator", "30"]);
    let config = Config::load(home.path()).unwrap();
    let key = public_key(&config);

    let mut same_height = 0;
    for kill in 0..KILLS {
        let before = last_signed(&config);
        let mut validator = Process::start(home.path());
        let started = Instant::now();
        let first = loop {
            let last = last_signed(&config);
            if last != before {
                break last;
            }
            let ended = validator.0.try_wait().unwrap();
            assert!(ended.is_none(), "start {kill} ended after {before:?}");
            assert!(
                started.elapsed() < Duration::from_secs(60),
                "start {kill} signs nothing after {before:?}, Go is at {}",
                net.height()
            );
            sleep(Duration::from_millis(2)).await;
        };
        same_height += u32::from(first.0 == before.0);
        sleep(Duration::from_millis(random(&mut state) % 501)).await;
        drop(validator);
    }
    assert!(same_height > 0, "never came back to the height of a kill");

    let validator = Process::start(home.path());
    net.reach(net.height() + 5).await;
    drop(validator);
    drop(net);
    eprintln!("{same_height} of {KILLS} starts went on in the same height");

    // The last kill can have torn a record that nothing depended on yet.
    repair(&config.home.join(&config.consensus.wal_file)).unwrap();
    check_signatures(&config, &key);
}
