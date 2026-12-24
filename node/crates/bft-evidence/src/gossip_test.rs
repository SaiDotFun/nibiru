use std::time::Duration;

use nibiru_bft::EvidencePool;
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{
    NetAddress, NodeId, NodeInfo, Switch, SwitchBuilder, SwitchConfig,
};
use tokio::time::timeout;

use super::*;
use crate::testutil::{chain, evidence, Chain};

/// A switch whose peers all have `height`, with gossip for `pool`.
async fn start(pool: Arc<Pool>, height: i64) -> (Switch, NetAddress) {
    let key = PrivateKey::generate();
    let id = NodeId::from(key.public());
    let info = NodeInfo::new(id, "net", "test", "tcp://127.0.0.1:26656");
    let config = SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    };
    let mut builder = SwitchBuilder::new(config, key, info);
    let mut events = builder.register(&[CHANNEL], 100).unwrap();
    let (switch, addr) = builder
        .start(Some(([127, 0, 0, 1], 0).into()))
        .await
        .unwrap();
    let (forward, queue) = mpsc::channel(100);
    tokio::spawn(async move {
        while let Some(event) = events.recv().await {
            if let PeerEvent::Up(peer) = &event {
                peer.set_height(height);
            }
            if forward.send(event).await.is_err() {
                return;
            }
        }
    });
    tokio::spawn(gossip(queue, pool));
    (switch, NetAddress::new(id, addr.unwrap()))
}

async fn until(what: &str, done: impl Fn() -> bool) {
    let wait = async {
        while !done() {
            sleep(Duration::from_millis(10)).await;
        }
    };
    timeout(Duration::from_secs(20), wait).await.expect(what);
}

fn count(pool: &Pool) -> usize {
    pool.pending(-1).0.len()
}

fn pools(chain: &Chain) -> [Arc<Pool>; 2] {
    ["a", "b"].map(|name| Arc::new(chain.pool(name)))
}

#[tokio::test(flavor = "multi_thread")]
async fn peers_get_old_and_new_evidence() {
    let chain = chain();
    let [a, b] = pools(&chain);
    a.add(evidence(&chain, "votes_prevotes")).unwrap();
    let (switch_a, _) = start(a.clone(), 16).await;
    let (_switch_b, addr) = start(b.clone(), 16).await;
    switch_a.dial(addr).await.unwrap();
    until("old evidence", || count(&b) == 1).await;
    b.add(evidence(&chain, "light_made_up_state")).unwrap();
    until("new evidence, the other way", || count(&a) == 2).await;
    assert_eq!(a.pending(-1), b.pending(-1));
    assert_eq!(switch_a.peers().len(), 1);
}

#[tokio::test(flavor = "multi_thread")]
async fn waits_until_the_peer_has_the_block() {
    let chain = chain();
    let [a, b] = pools(&chain);
    a.add(evidence(&chain, "votes_precommits")).unwrap();
    // The evidence is from height 9.
    let (switch_a, _) = start(a, 9).await;
    let (_switch_b, addr) = start(b.clone(), 16).await;
    switch_a.dial(addr).await.unwrap();
    sleep(Duration::from_millis(300)).await;
    assert_eq!(count(&b), 0);
    switch_a.peers()[0].set_height(10);
    until("evidence", || count(&b) == 1).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn drops_peers_that_send_bad_evidence() {
    let chain = chain();
    let [a, b] = pools(&chain);
    let (switch_a, _) = start(a, 16).await;
    let (switch_b, addr) = start(b.clone(), 16).await;
    let Evidence::DuplicateVote(mut bad) = evidence(&chain, "votes_prevotes")
    else {
        unreachable!()
    };
    bad.validator_power += 1;
    let list = pb::EvidenceList {
        evidence: vec![(&Evidence::DuplicateVote(bad)).into()],
    };
    for bytes in [Bytes::from_static(b"\xff"), list.encode_to_vec().into()] {
        until("a connection", || {
            switch_a.peers().is_empty() && switch_b.peers().is_empty()
        })
        .await;
        switch_a.dial(addr).await.unwrap();
        until("both sides", || !switch_b.peers().is_empty()).await;
        assert!(switch_a.peers()[0].send(CHANNEL.id, bytes).await);
        until("the end", || switch_b.peers().is_empty()).await;
    }
    assert_eq!(count(&b), 0);
}

#[test]
fn sends_only_what_the_peer_can_check() {
    let chain = chain();
    let ev = evidence(&chain, "votes_prevotes");
    let mut params = chain.state.consensus_params.evidence;
    params.max_age_num_blocks = 5;
    let answers = [0, 4, 5, 9, 10].map(|height| can_check(height, &ev, &params));
    assert_eq!(answers, [None, None, Some(true), Some(true), Some(false)]);
    // From height 3, with a conflicting block at height 9.
    let ev = evidence(&chain, "light_made_up_state");
    params.max_age_num_blocks = 8;
    let answers = [4, 10, 11, 12].map(|height| can_check(height, &ev, &params));
    assert_eq!(answers, [None, None, Some(true), Some(false)]);
}

/// See `bft-proto/testdata/messages` for the format.
#[test]
fn accepts_the_messages_that_go_accepts() {
    let lines = include_str!("../../bft-proto/testdata/messages.txt");
    let (mut accepted, mut refused) = (0, 0);
    for line in lines.lines() {
        let mut fields = line.splitn(4, ' ');
        let mut field = || fields.next().unwrap();
        let (reactor, outcome) = (field(), field());
        let (bytes, change) = (hex::decode(field()).unwrap(), field());
        if reactor != "evidence" {
            continue;
        }
        let ours = decode(bytes.into()).is_ok();
        assert_eq!(ours, outcome == "accept", "{change}");
        *(if ours { &mut accepted } else { &mut refused }) += 1;
    }
    assert!(accepted > 200 && refused > 200, "{accepted}, {refused}");
}
