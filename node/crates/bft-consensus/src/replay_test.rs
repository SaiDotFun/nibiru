//! A node that starts again from its log.

use nibiru_bft_types::*;
use VoteType::{Precommit, Prevote};

use crate::testing::Net;
use crate::{FullBlock, Input, Step};

/// Our precommit for a block.
fn is_our_lock(input: &Input) -> bool {
    matches!(input, Input::Vote { vote, peer: None }
        if vote.vote_type == Precommit && !vote.block_id.is_zero())
}

/// Validator 1 votes twice in `round`. Its vote for `b` is refused, and
/// counts when it comes again after a claim. The last part of `b` comes
/// after our own prevote.
fn lock_late(net: &mut Net, round: i32, b: &FullBlock) {
    let other = net.block(99).id;
    net.votes(Prevote, round, &other, &[1]);
    net.votes(Prevote, round, &b.id, &[1, 2, 3]);
    let proposal = net.sign_proposal(net.proposer(), round, -1, b);
    net.input(Input::Proposal {
        proposal,
        peer: Some("peer".into()),
    });
    net.fire(Step::Propose);
    net.parts(round, b);
    net.input(Input::PeerMaj23 {
        height: 1,
        round,
        vote_type: Prevote,
        block_id: b.id.clone(),
        peer: "peer".into(),
    });
    assert_ne!(net.own(Precommit, round), Some(b.id.clone()));
    net.votes(Prevote, round, &b.id, &[1]);
    assert_eq!(net.own(Precommit, round), Some(b.id.clone()));
}

fn lock(net: &Net) -> (i32, Option<BlockId>) {
    let rs = net.rs();
    (
        rs.locked_round,
        rs.locked_block.as_ref().map(|b| b.id.clone()),
    )
}

/// Locked on our own block in round 0, then on another one in round 2.
fn locked_twice() -> (Net, FullBlock, FullBlock) {
    let mut net = Net::new(4);
    net.input(Input::Start);
    net.fire(Step::NewHeight);
    let a = net.proposed();
    net.votes(Prevote, 0, &a.id, &[1, 2]);
    assert_eq!(lock(&net), (0, Some(a.id.clone())));
    let b = net.block(2);
    lock_late(&mut net, 2, &b);
    assert_eq!(lock(&net), (2, Some(b.id.clone())));
    (net, a, b)
}

#[test]
fn restores_the_last_lock() {
    let (net, a, b) = locked_twice();
    let mut again = net.restarted(net.log.clone());
    assert_eq!(lock(&again), (2, Some(b.id.clone())));
    assert_eq!(again.rs().valid_round, 2);

    // The others go on to round 3 without agreeing on anything.
    again.votes(Prevote, 3, &a.id, &[1]);
    again.votes(Prevote, 3, &BlockId::default(), &[2, 3]);
    assert_eq!(again.rs().round, 3);
    let other = again.block(3);
    again.propose(again.proposer(), 3, -1, &other);
    assert_eq!(again.own(Prevote, 3), Some(b.id));
}

/// The log up to our first precommit gives the first lock, and later votes
/// in the log release it.
#[test]
fn follows_the_order_of_the_log() {
    let (net, a, _) = locked_twice();
    let first = net.log.iter().position(is_our_lock).unwrap();
    let mut log = net.log[..=first].to_vec();
    let again = net.restarted(log.clone());
    assert_eq!(lock(&again), (0, Some(a.id)));
    // The precommits bring us to round 1, where the prevotes count.
    for kind in [Precommit, Prevote] {
        for by in 1..4 {
            log.push(Input::Vote {
                vote: net.sign(by, kind, 1, &BlockId::default()),
                peer: Some("peer".into()),
            });
        }
    }
    let released = net.restarted(log.clone());
    assert_eq!(released.rs().round, 1);
    assert_eq!(lock(&released), (-1, None));

    // That replay signed the precommit again.
    log.push(net.log[first].clone());
    let released = net.restarted(log);
    assert_eq!(lock(&released), (-1, None));
}

/// We precommitted nil in round 0, so only the proposal of round 1 says that
/// round 0 had +2/3 prevotes for its block.
#[test]
fn completes_a_proposal_that_names_an_earlier_round() {
    let mut net = Net::new(4);
    net.input(Input::Start);
    net.fire(Step::NewHeight);
    let a = net.proposed();
    let nil = BlockId::default();
    let other = net.block(99).id;
    net.votes(Prevote, 0, &other, &[1]);
    net.votes(Prevote, 0, &a.id, &[1, 2]);
    net.votes(Prevote, 0, &nil, &[3]);
    net.fire(Step::PrevoteWait);
    assert_eq!(net.own(Precommit, 0), Some(nil.clone()));
    net.votes(Precommit, 0, &nil, &[1, 2, 3]);
    if net.rs().round == 0 {
        net.fire(Step::PrecommitWait);
    }
    net.input(Input::PeerMaj23 {
        height: 1,
        round: 0,
        vote_type: Prevote,
        block_id: a.id.clone(),
        peer: "peer".into(),
    });
    net.votes(Prevote, 0, &a.id, &[1]);
    net.propose(net.proposer(), 1, 0, &a);
    assert_eq!(net.own(Prevote, 1), Some(a.id.clone()));

    let mut again = net.restarted(net.log.clone());
    again.votes(Prevote, 1, &a.id, &[2, 3]);
    assert_eq!(again.own(Precommit, 1), Some(a.id));
}

/// After a restart this node proposes its locked block again and names the round
/// of its lock. It counts the +2/3 prevotes of that round, so it votes at once.
#[test]
fn proposes_its_locked_block_after_a_restart() {
    let (net, a, b) = locked_twice();
    let mut again = net.restarted(net.log.clone());
    // Validator 0, this node, proposes in round 4.
    again.votes(Prevote, 4, &a.id, &[1]);
    again.votes(Prevote, 4, &BlockId::default(), &[2, 3]);
    let proposal = again.rs().proposal.as_ref().expect("our proposal");
    assert_eq!((proposal.round, proposal.pol_round), (4, 2));
    assert_eq!(proposal.block_id, b.id);
    assert_eq!(again.own(Prevote, 4), Some(b.id));
}
