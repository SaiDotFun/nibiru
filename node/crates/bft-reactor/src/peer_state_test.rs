use ed25519_consensus::SigningKey;
use rand::rngs::StdRng;
use rand::SeedableRng;
use VoteType::{Precommit, Prevote};

use super::*;

fn step(
    height: i64,
    round: i32,
    step: Step,
    last_commit_round: i32,
) -> NewRoundStep {
    NewRoundStep {
        height,
        round,
        step,
        seconds_since_start: 0,
        last_commit_round,
    }
}

fn peer_at(height: i64, round: i32) -> PeerState {
    let mut peer = PeerState::default();
    peer.new_round_step(&step(height, round, Step::Propose, 0));
    peer
}

fn ones(bits: &Option<BitArray>) -> Vec<usize> {
    bits.as_ref()
        .map(|b| b.ones().collect())
        .unwrap_or_default()
}

fn header(total: u32) -> PartSetHeader {
    PartSetHeader {
        total,
        hash: vec![total as u8; 32].into(),
    }
}

fn proposal(height: i64, round: i32, pol_round: i32, total: u32) -> Proposal {
    Proposal {
        height,
        round,
        pol_round,
        block_id: BlockId {
            hash: vec![1; 32].into(),
            parts: header(total),
        },
        timestamp: Time::ZERO,
        signature: Bytes::new(),
    }
}

/// Four validators, of whom `voters` precommit one block.
fn precommits(height: i64, round: i32, voters: &[usize]) -> VoteSet {
    let keys: Vec<_> = (0..4).map(|i| SigningKey::from([i; 32])).collect();
    let public = |key: &SigningKey| PublicKey(key.verification_key().to_bytes());
    let validators = ValidatorSet::new(
        keys.iter().map(|k| Validator::new(public(k), 10)).collect(),
    )
    .unwrap();
    let mut set = VoteSet::new(
        "test",
        height,
        round,
        Precommit,
        Arc::new(validators.clone()),
        false,
    );
    for &i in voters {
        let validator = validators.get(i as i32).unwrap();
        let key = keys
            .iter()
            .find(|k| public(k) == validator.pub_key)
            .unwrap();
        let mut vote = Vote {
            vote_type: Precommit,
            height,
            round,
            block_id: proposal(height, round, -1, 1).block_id,
            timestamp: Time::ZERO,
            validator_address: validator.address.clone(),
            validator_index: i as i32,
            signature: Bytes::new(),
            extension: Bytes::new(),
            extension_signature: Bytes::new(),
        };
        vote.signature = Bytes::copy_from_slice(
            &key.sign(&vote.sign_bytes("test")).to_bytes(),
        );
        assert_eq!(set.add(Arc::new(vote)), Ok(true));
    }
    set
}

#[test]
fn a_new_round_forgets_the_proposal_and_votes() {
    let mut peer = peer_at(5, 1);
    peer.ensure_votes(5, 4);
    peer.set_has_proposal(&proposal(5, 1, 0, 3));
    peer.set_has_part(5, 1, 2);
    peer.set_has_part(5, 0, 1);
    peer.set_has_part(5, 1, 99);
    peer.set_has_vote(5, 1, Prevote, 3);
    peer.set_has_vote(5, 1, Prevote, -1);
    peer.set_has_vote(5, 1, Prevote, 99);
    assert_eq!((peer.proposal, peer.pol_round), (true, 0));
    assert_eq!(
        (ones(&peer.parts), ones(&peer.prevotes)),
        (vec![2], vec![3])
    );

    // The same step again and older ones change nothing.
    let before = peer.clone();
    let old = [
        (5, 1, Step::Propose),
        (5, 0, Step::Commit),
        (4, 9, Step::Commit),
    ];
    for (height, round, at) in old {
        peer.new_round_step(&step(height, round, at, 0));
        assert_eq!(peer, before);
    }
    peer.new_round_step(&step(5, 1, Step::Prevote, 0));
    assert_eq!(ones(&peer.prevotes), [3]);

    peer.new_round_step(&step(5, 2, Step::Propose, 0));
    assert_eq!((peer.proposal, peer.pol_round), (false, -1));
    assert_eq!((peer.parts, peer.prevotes), (None, None));
}

#[test]
fn precommits_become_the_last_commit_of_the_next_height() {
    let mut peer = peer_at(5, 1);
    peer.ensure_votes(5, 4);
    peer.set_has_vote(5, 1, Precommit, 2);
    let mut other = peer.clone();

    peer.new_round_step(&step(6, 0, Step::NewHeight, 1));
    assert_eq!(
        (peer.last_commit_round, ones(&peer.last_commit)),
        (1, vec![2])
    );
    peer.set_has_vote(5, 1, Precommit, 0);
    assert_eq!(ones(&peer.last_commit), [0, 2]);

    // It was decided in a round that we did not follow.
    other.new_round_step(&step(6, 0, Step::NewHeight, 3));
    assert_eq!((other.last_commit_round, other.last_commit), (3, None));
}

#[test]
fn sends_each_vote_once() {
    let mut rng = StdRng::seed_from_u64(1);
    let set = precommits(5, 1, &[0, 1, 3]);
    let mut peer = peer_at(5, 1);
    peer.ensure_votes(5, 4);
    peer.set_has_vote(5, 1, Precommit, 1);
    let mut sent = vec![];
    while let Some(vote) = peer.pick_vote(Votes::Set(&set), &mut rng) {
        peer.set_has_vote(
            vote.height,
            vote.round,
            vote.vote_type,
            vote.validator_index,
        );
        sent.push(vote.validator_index);
    }
    sent.sort();
    assert_eq!(sent, [0, 3]);
    // Of no use to a peer at another height.
    assert_eq!(peer_at(9, 0).pick_vote(Votes::Set(&set), &mut rng), None);
}

/// A peer in another round gets the commit of round 1, and keeps what it has
/// of it when it moves between rounds.
#[test]
fn a_peer_behind_gets_the_commit() {
    let mut rng = StdRng::seed_from_u64(1);
    let set = precommits(5, 1, &[0, 1, 2]);
    let commit = set.make_extended_commit().unwrap();
    let mut peer = peer_at(5, 0);
    let vote = peer.pick_vote(Votes::Commit(&commit), &mut rng).unwrap();
    assert_eq!(peer.catchup_commit_round, 1);
    peer.set_has_vote(5, 1, Precommit, vote.validator_index);
    let first = vec![vote.validator_index as usize];
    assert_eq!(ones(&peer.catchup_commit), first);

    peer.new_round_step(&step(5, 1, Step::Propose, 0));
    assert_eq!(ones(&peer.precommits), first);
    peer.set_has_vote(5, 1, Precommit, 3);
    peer.new_round_step(&step(5, 2, Step::Propose, 0));
    assert_eq!(peer.precommits, None);
    assert!(
        ones(&peer.catchup_commit).contains(&3)
            && peer.catchup_commit_round == 1
    );
}

#[test]
fn a_valid_block_from_another_round_counts_only_for_a_commit() {
    let mut peer = peer_at(5, 1);
    peer.new_valid_block(5, 0, header(2), BitArray::new(2), false);
    peer.new_valid_block(4, 1, header(2), BitArray::new(2), true);
    assert_eq!(peer.parts, None);
    peer.new_valid_block(
        5,
        0,
        header(2),
        BitArray::from_fn(2, |i| i == 1),
        true,
    );
    assert_eq!((peer.parts_header.total, ones(&peer.parts)), (2, vec![1]));
    // A later proposal does not reset the parts.
    peer.set_has_proposal(&proposal(5, 1, -1, 3));
    assert_eq!((peer.proposal, ones(&peer.parts)), (true, vec![1]));
}

#[test]
fn listed_votes_replace_what_we_knew_for_that_block() {
    let bits =
        |set: &'static [usize]| BitArray::from_fn(4, move |i| set.contains(&i));
    let mut peer = peer_at(5, 1);
    peer.ensure_votes(5, 4);
    for index in [0, 1] {
        peer.set_has_vote(5, 1, Prevote, index);
    }
    // Votes 1 and 2 are for the block. The peer has only 2, and 0 is for another.
    peer.vote_set_bits(5, 1, Prevote, &bits(&[2]), Some(&bits(&[1, 2])));
    assert_eq!(ones(&peer.prevotes), [0, 2]);
    peer.vote_set_bits(5, 1, Prevote, &bits(&[3]), None);
    assert_eq!(ones(&peer.prevotes), [3]);
    peer.vote_set_bits(5, 1, Prevote, &BitArray::new(0), None);
    assert_eq!(ones(&peer.prevotes), [3]);
    // An array of another size cannot change ours.
    peer.vote_set_bits(5, 1, Prevote, &BitArray::from_fn(200, |_| true), None);
    assert_eq!(peer.prevotes.as_ref().map(BitArray::size), Some(4));
}
