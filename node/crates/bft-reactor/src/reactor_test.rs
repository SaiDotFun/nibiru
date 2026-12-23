use std::net::SocketAddr;

use ed25519_consensus::SigningKey;
use nibiru_bft_consensus::{HeightVoteSet, Machine};
use nibiru_bft_crypto::PrivateKey;
use nibiru_bft_p2p::{
    NetAddress, NodeId, NodeInfo, SwitchBuilder, SwitchConfig,
};
use tokio::time::timeout;

use super::*;
use crate::testing::{config, genesis, Home};
use crate::{chain_state, Driver, Stopped};
use VoteType::{Precommit, Prevote};

pub(crate) const MINUTE: Duration = Duration::from_secs(60);

pub(crate) struct Net {
    pub switch: Switch,
    pub events: mpsc::Receiver<PeerEvent>,
    pub address: NetAddress,
}

pub(crate) async fn connect(seed: u8, peers: &[NetAddress]) -> Net {
    let key = PrivateKey::from_seed([seed; 32]);
    let id = NodeId::from(key.public());
    let mut config = SwitchConfig {
        allow_duplicate_ip: true,
        ..Default::default()
    };
    config.conn.flush_throttle = Duration::from_millis(5);
    let info = NodeInfo::new(id, "test-chain", "test", "127.0.0.1:1");
    let mut builder = SwitchBuilder::new(config, key, info);
    let events = builder.register(&CHANNELS, EVENT_QUEUE).unwrap();
    let listen = SocketAddr::from(([127, 0, 0, 1], 0));
    let (switch, bound) = builder.start(Some(listen)).await.unwrap();
    for peer in peers {
        switch.dial(*peer).await.unwrap();
    }
    Net {
        switch,
        events,
        address: NetAddress::new(id, bound.unwrap()),
    }
}

struct Running {
    switch: Switch,
    address: NetAddress,
    thread: std::thread::JoinHandle<Result<(), Stopped>>,
}

async fn start(
    seed: u8,
    home: &Home,
    state: State,
    peers: &[NetAddress],
) -> Running {
    let Net {
        switch,
        events,
        address,
    } = connect(seed, peers).await;
    let gossip = GossipConfig {
        maj23_sleep: Duration::from_millis(250),
        ..Default::default()
    };
    let reactor = Reactor::new(gossip, 1, switch.clone(), home.store.clone());
    let (send, start) = oneshot::channel();
    tokio::spawn(reactor.clone().run(events, start));
    home.app.noting.store(false, Ordering::Relaxed);
    let parts = home.parts(false, reactor.listener());
    let (driver, inbox) =
        Driver::new(config(Duration::from_millis(300)), state, parts).unwrap();
    assert!(send.send(inbox).is_ok());
    let runtime = tokio::runtime::Handle::current();
    let thread = std::thread::spawn(move || driver.run(&runtime));
    Running {
        switch,
        address,
        thread,
    }
}

async fn reach(homes: &[Home], height: i64) {
    let all = async {
        while homes
            .iter()
            .any(|home| home.store.height().unwrap() < height)
        {
            sleep(Duration::from_millis(20)).await;
        }
    };
    if timeout(MINUTE, all).await.is_err() {
        let heights: Vec<_> = homes
            .iter()
            .map(|home| home.store.height().unwrap())
            .collect();
        panic!("wanted height {height}, reached {heights:?}");
    }
}

/// Three of four validators make blocks. The fourth joins late, gets every
/// block and commit from their stores, and then all of them agree.
async fn late_validator_catches_up(vote_extensions_enable_height: i64) {
    let homes = [Home::new(), Home::new(), Home::new(), Home::new()];
    let state = genesis(&homes.each_ref(), vote_extensions_enable_height);
    let mut nodes: Vec<Running> = vec![];
    for i in 0..3 {
        let peers: Vec<_> = nodes.iter().map(|node| node.address).collect();
        nodes.push(start(i as u8 + 1, &homes[i], state.clone(), &peers).await);
    }
    reach(&homes[..3], 4).await;
    let peers: Vec<_> = nodes.iter().map(|node| node.address).collect();
    nodes.push(start(4, &homes[3], state, &peers).await);
    reach(&homes[3..], 4).await;
    let joined = homes[0].store.height().unwrap();
    reach(&homes, joined + 4).await;

    for height in 1..=joined + 4 {
        let ids = homes
            .each_ref()
            .map(|h| h.store.meta(height).unwrap().unwrap().block_id);
        assert!(
            ids.iter().all(|id| *id == ids[0]),
            "different blocks at height {height}"
        );
    }
    // It may still be catching up here, so its votes can take a while.
    let mut height = joined;
    let everyone_signed = async {
        loop {
            reach(&homes[..1], height + 1).await;
            let commit = homes[0].store.commit(height).unwrap().unwrap();
            if commit
                .signatures
                .iter()
                .all(|sig| sig.flag == BlockIdFlag::Commit)
            {
                return;
            }
            height += 1;
        }
    };
    if timeout(MINUTE, everyone_signed).await.is_err() {
        let last = homes[0].store.height().unwrap();
        let flags = (last - 5..last).map(|height| {
            let commit = homes[0].store.commit(height).unwrap().unwrap();
            commit
                .signatures
                .iter()
                .map(|sig| sig.flag)
                .collect::<Vec<_>>()
        });
        let heights = homes.each_ref().map(|home| home.store.height().unwrap());
        let flags: Vec<_> = flags.collect();
        panic!("no commit has all four votes: joined at {joined}, now {heights:?}, last {flags:?}");
    }

    for node in nodes {
        node.switch.stop().await;
        let ended = tokio::task::spawn_blocking(|| node.thread.join().unwrap());
        timeout(MINUTE, ended).await.unwrap().unwrap().unwrap();
    }
}

#[tokio::test(flavor = "multi_thread")]
async fn a_late_validator_catches_up() {
    late_validator_catches_up(0).await;
}

#[tokio::test(flavor = "multi_thread")]
async fn a_late_validator_catches_up_with_vote_extensions() {
    late_validator_catches_up(1).await;
}

/// The node drops a peer for each of these, and keeps one that sends a message
/// of a kind it does not expect on the vote channel.
#[tokio::test(flavor = "multi_thread")]
async fn disconnects_a_peer_for_an_invalid_message() {
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let node = start(1, &home, state, &[]).await;
    let has_vote = Message::HasVote {
        height: 1,
        round: 0,
        vote_type: VoteType::Prevote,
        index: 0,
    };
    let first_height = |last_commit_round| {
        Message::NewRoundStep(NewRoundStep {
            height: 1,
            round: 0,
            step: Step::Propose,
            seconds_since_start: 0,
            last_commit_round,
        })
    };
    let huge = Message::Proposal(Proposal {
        height: 1,
        round: 0,
        pol_round: -1,
        block_id: BlockId {
            hash: vec![1; 32].into(),
            parts: PartSetHeader {
                total: u32::MAX,
                hash: vec![1; 32].into(),
            },
        },
        timestamp: Time::ZERO,
        signature: vec![1; 64].into(),
    });
    let cases = [
        (VOTE_CHANNEL, Bytes::from_static(b"\xff\xff"), true),
        (STATE_CHANNEL, first_height(0).encode(), true),
        (DATA_CHANNEL, huge.encode(), true),
        (VOTE_CHANNEL, has_vote.encode(), false),
        (STATE_CHANNEL, first_height(-1).encode(), false),
    ];
    for (i, (channel, bytes, drops)) in cases.into_iter().enumerate() {
        let mut net = connect(10 + i as u8, &[node.address]).await;
        let Some(PeerEvent::Up(peer)) = net.events.recv().await else {
            panic!("no peer")
        };
        assert!(peer.send(channel, bytes).await);
        let wait = if drops {
            MINUTE
        } else {
            Duration::from_millis(500)
        };
        let dropped = timeout(wait, peer.closed()).await.is_ok();
        assert_eq!(dropped, drops, "case {i}");
        net.switch.stop().await;
    }
    node.switch.stop().await;
}

/// Steps can arrive out of order. The mempool reads the height.
#[tokio::test(flavor = "multi_thread")]
async fn an_old_step_does_not_lower_the_height_of_a_peer() {
    let home = Home::new();
    let state = genesis(&[&home], 0);
    let node = start(1, &home, state, &[]).await;
    let mut net = connect(2, &[node.address]).await;
    let Some(PeerEvent::Up(peer)) = net.events.recv().await else {
        panic!("no peer")
    };
    let seen = timeout(MINUTE, async {
        loop {
            if let Some(seen) = node.switch.peer(&net.address.id) {
                return seen;
            }
            sleep(Duration::from_millis(5)).await;
        }
    });
    let seen = seen.await.unwrap();
    for height in [6, 5] {
        let step = Message::NewRoundStep(NewRoundStep {
            height,
            round: 0,
            step: Step::Propose,
            seconds_since_start: 0,
            last_commit_round: 0,
        });
        assert!(peer.send(STATE_CHANNEL, step.encode()).await);
    }
    // The node drops us for this, so by then it has read both steps.
    assert!(
        peer.send(STATE_CHANNEL, Bytes::from_static(b"\xff\xff"))
            .await
    );
    timeout(MINUTE, seen.closed()).await.unwrap();
    assert_eq!(seen.height(), 6);
    net.switch.stop().await;
    node.switch.stop().await;
}

/// We are in height 5, round 2. For each place that a peer can be in: the
/// height, type and round of the first vote that it gets.
#[test]
fn sends_the_most_useful_vote_first() {
    let key = SigningKey::from([1; 32]);
    let public = PublicKey(key.verification_key().to_bytes());
    let validators =
        Arc::new(ValidatorSet::new(vec![Validator::new(public, 10)]).unwrap());
    let vote = |height, vote_type, round| {
        let parts = PartSetHeader {
            total: 1,
            hash: vec![1; 32].into(),
        };
        let mut vote = Vote {
            vote_type,
            height,
            round,
            block_id: BlockId {
                hash: vec![1; 32].into(),
                parts,
            },
            timestamp: Time::ZERO,
            validator_address: validators.get(0).unwrap().address.clone(),
            validator_index: 0,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        let signature = key.sign(&vote.sign_bytes("test-chain")).to_bytes();
        vote.signature = Bytes::copy_from_slice(&signature);
        Arc::new(vote)
    };
    let commit = |height| {
        let mut set = VoteSet::new(
            "test-chain",
            height,
            1,
            Precommit,
            validators.clone(),
            false,
        );
        assert_eq!(set.add(vote(height, Precommit, 1)), Ok(true));
        set
    };

    let home = Home::new();
    let state = chain_state(&genesis(&[&home], 0), None);
    let machine =
        Machine::new(config(Duration::ZERO), state, None, None, Time::ZERO)
            .unwrap();
    let mut rs = machine.round_state().clone();
    (rs.height, rs.round, rs.step) = (5, 2, Step::Prevote);
    rs.last_commit = Some(commit(4));
    rs.votes = HeightVoteSet::new("test-chain", 5, validators.clone(), false);
    rs.votes.set_round(2);
    for round in 1..=2 {
        for vote_type in [Prevote, Precommit] {
            assert_eq!(rs.votes.add(vote(5, vote_type, round), &None), Ok(true));
        }
    }
    let stored = commit(3).make_extended_commit().unwrap();

    for (height, round, step, pol_round, first) in [
        (5, 0, Step::NewHeight, -1, Some((4, Precommit, 1))),
        (5, 2, Step::Propose, 1, Some((5, Prevote, 1))),
        (5, 2, Step::Propose, -1, Some((5, Prevote, 2))),
        (5, 2, Step::PrevoteWait, 1, Some((5, Prevote, 2))),
        (5, 2, Step::Precommit, 1, Some((5, Precommit, 2))),
        (5, 2, Step::Commit, 1, Some((5, Prevote, 2))),
        (5, 3, Step::Commit, 1, Some((5, Prevote, 1))),
        (5, 3, Step::Propose, -1, None),
        (4, 1, Step::Propose, -1, Some((4, Precommit, 1))),
        (3, 0, Step::Propose, -1, Some((3, Precommit, 1))),
        (2, 0, Step::Propose, -1, None),
        (6, 0, Step::Propose, -1, None),
    ] {
        let mut peer = PeerState {
            height,
            round,
            step: Some(step),
            pol_round,
            last_commit_round: 1,
            ..Default::default()
        };
        let picked = pick_vote(&rs, Some(&stored), &mut peer);
        let picked =
            picked.map(|vote| (vote.height, vote.vote_type, vote.round));
        assert_eq!(
            picked, first,
            "peer at {height}/{round}/{step:?}, POL round {pol_round}"
        );
    }
}
