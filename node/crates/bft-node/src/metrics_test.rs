use std::collections::{BTreeMap, BTreeSet};
use std::io::{Read, Write};
use std::process::{Command, Stdio};
use std::time::Instant;

use nibiru_bft_state::{CommittedBlock, Genesis};
use nibiru_bft_types::proto::abci::ResponseFinalizeBlock;
use nibiru_bft_types::{Block, BlockId, Commit, CommitSig, Header};

use super::*;
use crate::mainnet_test::genesis;
use crate::node_test::{ports, reach, start, Localnet};
use crate::test_locks::spawn;
use crate::{Config, Role};

/// The answer of a metrics server.
#[derive(Debug, Default)]
struct Answer {
    /// By family, its type.
    types: BTreeMap<String, String>,
    /// By family, the names of its samples with their labels. The value of a
    /// label is left out, except for the limits of a histogram.
    shapes: BTreeMap<String, BTreeSet<String>>,
    /// By sample, without its labels. Of a histogram, only sum and count.
    values: BTreeMap<String, f64>,
    /// By sample with its labels.
    samples: BTreeMap<String, f64>,
}

impl Answer {
    fn parse(text: &str) -> Self {
        let mut answer = Self::default();
        let mut family = String::new();
        for line in text.lines() {
            if let Some(line) = line.strip_prefix("# TYPE ") {
                let (name, kind) = line.split_once(' ').unwrap();
                family = name.into();
                answer.types.insert(name.into(), kind.into());
                continue;
            }
            if line.starts_with('#') || line.is_empty() {
                continue;
            }
            let (sample, value) = line.rsplit_once(' ').unwrap();
            let (name, labels) = sample.split_once('{').unwrap_or((sample, ""));
            let mut labels: Vec<_> = labels
                .trim_end_matches('}')
                .split(',')
                .map(|label| match label.split_once('=') {
                    Some((key, _)) if key != "le" => key,
                    _ => label,
                })
                .collect();
            labels.sort();
            answer
                .shapes
                .entry(family.clone())
                .or_default()
                .insert(format!("{name} {}", labels.join(",")));
            let value = value.parse().unwrap();
            answer.values.insert(name.into(), value);
            answer.samples.insert(sample.into(), value);
        }
        answer
    }

    fn of(addr: &str) -> Self {
        let mut stream = std::net::TcpStream::connect(addr).unwrap();
        write!(
            stream,
            "GET /metrics HTTP/1.1\r\nHost: node\r\nConnection: close\r\n\r\n"
        )
        .unwrap();
        let mut reply = String::new();
        stream.read_to_string(&mut reply).unwrap();
        let (head, body) = reply.split_once("\r\n\r\n").unwrap();
        assert!(head.starts_with("HTTP/1.1 200"), "{head}");
        assert!(head.to_lowercase().contains("text/plain; version=0.0.4"));
        // A long answer of Go comes in chunks, each after its size.
        if head.to_lowercase().contains("transfer-encoding: chunked") {
            return Self::parse(&join_chunks(body));
        }
        Self::parse(body)
    }

    fn value(&self, name: &str) -> f64 {
        let name = format!("cometbft_{name}");
        *self
            .values
            .get(&name)
            .unwrap_or_else(|| panic!("no {name}"))
    }
}

/// Whether both nodes measured the same prevotes of a proposer. The times are
/// in the votes, in nanoseconds, so a wrong rule does not give the same value.
fn same_delays(a: &Answer, b: &Answer) -> bool {
    a.samples.iter().any(|(full, of_a)| {
        let same = |sample: &str| {
            let (Some(a), Some(b)) =
                (a.samples.get(sample), b.samples.get(sample))
            else {
                return false;
            };
            (a - b).abs() < 1e-9
        };
        full.contains("_full_prevote_delay{")
            && *of_a > 0.0
            && same(full)
            && same(&full.replace("_full_", "_quorum_"))
    })
}

fn join_chunks(mut body: &str) -> String {
    let mut text = String::new();
    while let Some((size, rest)) = body.split_once("\r\n") {
        let size = usize::from_str_radix(size, 16).unwrap();
        if size == 0 {
            break;
        }
        text += &rest[..size];
        body = &rest[size + 2..];
    }
    text
}

/// Runs a validator beside Go validators, and compares what both serve.
#[tokio::test(flavor = "multi_thread")]
async fn serves_what_a_go_node_serves() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator"]);
    let config = Config::load(home.path()).unwrap();
    let node = start(&config, Role::Validator).await;
    let addr = &config.instrumentation.prometheus_listen_addr;

    // The application of the localnet refuses it.
    let bad = "bad";
    net.get(&format!("broadcast_tx_sync?tx=\"{bad}\""));
    let pool = node.txs.clone();
    let refused =
        tokio::task::spawn_blocking(move || pool.check_tx(bad.into(), None));
    assert_ne!(refused.await.unwrap().unwrap().code, 0);

    // Until this validator has signed and has all its peers, which it dials
    // one after the other, and both have the same last block and have seen the
    // same prevotes.
    let begin = Instant::now();
    let signed = "cometbft_consensus_validator_last_signed_height";
    let same = [
        "consensus_height",
        "consensus_latest_block_height",
        "consensus_validators",
        "consensus_validators_power",
        "consensus_missing_validators",
        "consensus_missing_validators_power",
        "consensus_byzantine_validators",
        "consensus_byzantine_validators_power",
        "consensus_num_txs",
        "consensus_block_size_bytes",
    ];
    let (ours, go) = loop {
        assert!(begin.elapsed() < Duration::from_secs(60), "no common block");
        let (go, ours) = (Answer::of(&net.metrics), Answer::of(addr));
        let after = Answer::of(&net.metrics);
        let values = |a: &Answer| same.map(|name| a.value(name));
        let height = |a: &Answer| a.value("consensus_latest_block_height");
        // Go may answer in the middle of an update, so it is asked twice.
        if ours.values.contains_key(signed)
            && ours.value("p2p_peers") == 3.0
            && height(&go) == height(&ours)
            && same_delays(&ours, &go)
            && values(&go) == values(&after)
        {
            assert_eq!(values(&ours), values(&go), "{same:?}");
            break (ours, go);
        }
        sleep(Duration::from_millis(20)).await;
    };

    for (name, kind) in &ours.types {
        assert_eq!(Some(kind), go.types.get(name), "{name}");
        assert_eq!(ours.shapes[name], go.shapes[name], "{name}");
    }
    assert_eq!(ours.types.len(), 27, "{:?}", ours.types.keys());
    assert_eq!(ours.value("mempool_failed_txs"), 1.0);
    assert_eq!(go.value("mempool_failed_txs"), 1.0);
    assert_eq!(ours.value("blocksync_syncing"), 0.0);
    let last = ours.value("consensus_latest_block_height");
    // The commit of a block is in the next one.
    assert!(ours.value("consensus_validator_last_signed_height") <= last);
    assert!(ours.value("state_block_processing_time_count") > 0.0);

    node.stop().await.unwrap();
    std::net::TcpListener::bind(addr).expect("nobody listens any more");
}

#[tokio::test(flavor = "multi_thread")]
async fn a_follower_shows_when_it_has_caught_up() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &[]);
    let config = Config::load(home.path()).unwrap();
    net.reach(5).await;
    let node = start(&config, Role::Follower).await;
    reach(&net, &node, 5).await;
    let begin = Instant::now();
    let addr = &config.instrumentation.prometheus_listen_addr;
    while Answer::of(addr).value("blocksync_syncing") != 0.0 {
        assert!(begin.elapsed() < Duration::from_secs(20), "still syncing");
        sleep(Duration::from_millis(20)).await;
    }
    assert!(Answer::of(addr).value("consensus_latest_block_height") >= 5.0);
    node.stop().await.unwrap();
}

/// The node runs without its key at first, and does not vote.
#[tokio::test(flavor = "multi_thread")]
async fn a_signer_that_connects_late_is_in_the_metrics() {
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator"]);
    let mut config = Config::load(home.path()).unwrap();
    let listen = format!("tcp://127.0.0.1:{}", ports());
    config.base.priv_validator_laddr = listen.clone();
    let node = start(&config, Role::Validator).await;
    let addr = &config.instrumentation.prometheus_listen_addr;
    let signed = "cometbft_consensus_validator_last_signed_height";
    let begin = Instant::now();
    let wait = Duration::from_millis(100);

    let height = || Answer::of(addr).value("consensus_latest_block_height");
    while Answer::of(addr).value("blocksync_syncing") != 0.0 {
        assert!(begin.elapsed() < Duration::from_secs(60), "still syncing");
        sleep(wait).await;
    }
    let first = height();
    while height() < first + 2.0 {
        assert!(begin.elapsed() < Duration::from_secs(60), "no blocks");
        sleep(wait).await;
    }
    assert!(!Answer::of(addr).values.contains_key(signed));

    let mut go = Command::new("go");
    go.args(["run", "./node/crates/bft-node/testdata/localnet"])
        .arg(home.path())
        .args(["signer", &listen])
        .current_dir(concat!(env!("CARGO_MANIFEST_DIR"), "/../../.."))
        .stdin(Stdio::piped());
    let mut signer = spawn(&mut go).unwrap();
    let begin = Instant::now();
    while !Answer::of(addr).values.contains_key(signed) {
        assert!(begin.elapsed() < Duration::from_secs(60), "no vote of ours");
        sleep(wait).await;
    }
    assert_eq!(Answer::of(addr).value("consensus_validator_power"), 10.0);

    node.stop().await.unwrap();
    // This closes its standard input, which ends it.
    drop(signer.stdin.take());
    assert!(signer.wait().unwrap().success());
    drop(net);
}

/// A block at `height`, whose last commit has one signature with `flag`.
fn block(height: i64, flag: BlockIdFlag) -> BlockRun {
    let genesis = Genesis::from_json(genesis("metrics-1").as_bytes()).unwrap();
    let mut before = genesis.state;
    before.last_block_height = height - 1;
    before.last_validators = before.validators.clone();
    let block = Block {
        header: Header {
            height,
            time: before.last_block_time,
            ..Default::default()
        },
        txs: vec!["a".into(), "b".into()],
        evidence: vec![],
        last_commit: Commit {
            signatures: vec![CommitSig {
                flag,
                ..Default::default()
            }],
            ..Default::default()
        },
    };
    let block = CommittedBlock {
        block: Arc::new(block),
        id: BlockId::default(),
        results: Arc::new(ResponseFinalizeBlock::default()),
    };
    BlockRun {
        block: Arc::new(block),
        before,
        finalize_time: Duration::from_millis(7),
    }
}

#[test]
fn counts_the_blocks_that_this_validator_missed() {
    let metrics = Metrics::new("cometbft", "metrics-1").unwrap();
    let first = block(2, BlockIdFlag::Commit);
    metrics.set_validator(&first.before.validators.validators()[0].address);
    metrics.record(&first, 100);
    metrics.record(&block(3, BlockIdFlag::Absent), 100);
    metrics.record(&block(4, BlockIdFlag::Nil), 100);

    let text = String::from_utf8(metrics.text().unwrap()).unwrap();
    let answer = Answer::parse(&text);
    for (name, want) in [
        ("consensus_height", 5.0),
        ("consensus_latest_block_height", 4.0),
        ("consensus_validator_power", 10.0),
        ("consensus_validator_last_signed_height", 2.0),
        ("consensus_validator_missed_blocks", 2.0),
        ("consensus_missing_validators", 0.0),
        ("consensus_num_txs", 2.0),
        ("consensus_total_txs", 6.0),
        ("state_block_processing_time_sum", 21.0),
        ("state_block_processing_time_count", 3.0),
    ] {
        assert_eq!(answer.value(name), want, "{name}");
    }
    metrics.record(&block(5, BlockIdFlag::Absent), 100);
    assert_eq!(metrics.missing_validators.get(), 1);
    assert_eq!(metrics.missing_validators_power.get(), 10);
}
