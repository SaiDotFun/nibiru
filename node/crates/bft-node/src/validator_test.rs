//! This node as one of four validators, the others being Go nodes. Needs `go`.

use std::collections::BTreeMap;
use std::time::Duration;

use nibiru_bft::Signer;
use nibiru_bft_wal::{FileSigner, Message, Record, Wal};
use tokio::time::timeout;

use crate::node_test::{start, Localnet};
use crate::{Config, Node, Role};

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

/// The Go validators have a quorum, so they go on while this node is stopped
/// and it must catch up first. It votes both times, never for a height that it
/// only synced, and never twice for one height, round and step.
#[tokio::test(flavor = "multi_thread")]
async fn votes_among_go_validators_and_again_after_a_restart() {
    // Shows where it stopped, if it does.
    let _ = tracing_subscriber::fmt()
        .with_max_level(tracing::Level::DEBUG)
        .with_ansi(false)
        .with_writer(std::io::stderr)
        .try_init();
    let home = tempfile::tempdir().unwrap();
    let net = Localnet::start(home.path(), &["validator"]);
    let config = Config::load(home.path()).unwrap();
    let base = &config.base;
    let key = FileSigner::load(
        &home.path().join(&base.priv_validator_key_file),
        &home.path().join(&base.priv_validator_state_file),
    )
    .unwrap()
    .public_key()
    .unwrap();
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

    // Each vote and proposal is in the log before it is sent.
    let mut log = Wal::open(home.path().join(&config.consensus.wal_file))
        .unwrap()
        .after_end_height(0)
        .unwrap()
        .unwrap();
    let mut signed = BTreeMap::new();
    while let Some(entry) = log.next_entry().unwrap() {
        let Record::Message { message, peer } = entry.record else {
            continue;
        };
        if !peer.is_empty() {
            continue;
        }
        let (height, round, step, id) = match message {
            Message::Vote(v) => {
                (v.height, v.round, format!("{:?}", v.vote_type), v.block_id)
            }
            Message::Proposal(p) => {
                (p.height, p.round, "Proposal".into(), p.block_id)
            }
            Message::BlockPart { .. } => continue,
        };
        let synced = 1..5;
        let synced_later = stopped + 2..stopped + 10;
        assert!(
            !synced.contains(&height) && !synced_later.contains(&height),
            "signed a {step} for height {height}, which it only synced"
        );
        let slot = (height, round, step);
        if let Some(before) = signed.insert(slot.clone(), id.clone()) {
            assert_eq!(before, id, "signed two different things for {slot:?}");
        }
    }
    assert!(signed.keys().any(|(height, ..)| *height < stopped + 2));
    assert!(signed.keys().any(|(height, ..)| *height >= stopped + 10));

    // The Go nodes would have put two different votes into a block.
    for height in 1..=net.height() {
        let block = net.get(&format!("block?height={height}"));
        let evidence = &block["block"]["evidence"]["evidence"];
        assert!(
            evidence.as_array().is_none_or(Vec::is_empty),
            "evidence in block {height}: {evidence}"
        );
    }
}
