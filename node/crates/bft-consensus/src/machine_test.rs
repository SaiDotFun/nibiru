//! The cases of `bft/consensus/state_test.go`, `mempool_test.go` and
//! `commit_wait_test.go`, without their goroutines, sleeps and channels.
//! `Net` plays the driver, the application and the other validators.

use super::*;
use crate::testing::*;
use Step::*;
use VoteType::{Precommit, Prevote};

const ALL: [usize; 3] = [1, 2, 3];

fn nil() -> BlockId {
    BlockId::default()
}

#[test]
fn proposer_rotates_with_heights() {
    let mut t = Net::new(4);
    t.start_round(0);
    assert_eq!(t.proposer(), 0);
    let b = t.proposed();
    t.votes(Precommit, 0, &b.id, &ALL);
    assert_eq!((t.rs().height, t.rs().round, t.proposer()), (2, 0, 1));
}

#[test]
fn proposer_rotates_with_rounds_and_skips() {
    let mut t = Net::new(4);
    t.start_round(2);
    for round in 2..6 {
        assert_eq!((t.rs().round, t.proposer()), (round, round as usize % 4));
        t.votes(Precommit, round, &nil(), &ALL);
        t.fire(PrecommitWait);
    }
}

#[test]
fn a_node_without_a_key_waits_for_a_proposal() {
    let mut t = Net::new(1);
    t.m.set_validator(None);
    t.start_round(0);
    assert!(t.rs().proposal.is_none());
    t.fire(Propose);
    assert!(t.saw(&Event::TimeoutPropose {
        height: 1,
        round: 0
    }));
    assert_eq!(t.rs().step, Step::Prevote);
    assert_eq!(t.own(Prevote, 0), None);
}

#[test]
fn one_validator_proposes_and_commits_alone() {
    let mut t = Net::new(1);
    t.hold_commit = true;
    t.start_round(0);
    let rs = t.rs();
    assert!(rs.proposal.is_some() && rs.proposal_block_parts.is_some());
    let b = rs.proposal_block.clone().unwrap();
    assert_eq!(t.own(Prevote, 0), Some(b.id.clone()));
    assert_eq!(t.own(Precommit, 0), Some(b.id.clone()));
    assert_eq!(rs.step, Commit);
    t.commit();
    assert_eq!(t.rs().height, 2);
    assert_eq!(t.rs().last_commit.as_ref().unwrap().maj23(), Some(&b.id));
}

#[test]
fn one_validator_without_a_proposal_votes_nil() {
    let mut t = Net::new(1);
    t.m.enter_prevote(1, 0);
    t.run_out();
    assert_eq!(t.own(Prevote, 0), Some(nil()));
    assert_eq!(t.own(Precommit, 0), Some(nil()));
}

/// TestStateBadProposal, TestProcessProposalAccept.
#[test]
fn a_refused_block_gets_nil_votes() {
    for accept in [true, false] {
        let mut t = Net::new(2);
        t.accept = accept;
        t.start_round(1);
        let b = t.block(1);
        t.propose(1, 1, -1, &b);
        let want = if accept { b.id.clone() } else { nil() };
        assert_eq!(t.own(Prevote, 1), Some(want.clone()));
        t.votes(Prevote, 1, &b.id, &[1]);
        if !accept {
            t.fire(PrevoteWait);
        }
        t.assert_precommit(
            1,
            &want,
            if accept { 1 } else { -1 },
            accept.then_some(&b),
        );
    }
}

/// TestStateOversizedBlock, TestRejectOversizedProposals.
#[test]
fn oversized_blocks_are_refused() {
    let t = Net::new(2);
    let b = t.sized_block(1, 3 * BLOCK_PART_SIZE as usize);
    assert_eq!(b.id.parts.total, 4);
    let size = b.parts.byte_size() as i64;
    // (max_bytes, proposal accepted, block accepted)
    for (max, proposal, block) in [
        (size, true, true),
        (size - 1, true, false),
        (3 * i64::from(BLOCK_PART_SIZE), false, false),
        (-1, true, true),
    ] {
        let mut t = Net::with(2, |_, state| state.max_block_bytes = max);
        t.start_round(1);
        t.propose(1, 1, -1, &b);
        assert_eq!(t.rs().proposal.is_some(), proposal, "max {max}");
        assert_eq!(t.rs().proposal_block.is_some(), block, "max {max}");
        if !block {
            t.fire(Propose);
        }
        let want = if block { b.id.clone() } else { nil() };
        assert_eq!(t.own(Prevote, 1), Some(want), "max {max}");
    }
}

#[test]
fn two_validators_commit_a_block() {
    let mut t = Net::new(2);
    t.start_round(0);
    let b = t.proposed();
    assert_eq!(t.own(Prevote, 0), Some(b.id.clone()));
    assert_eq!(t.own(Precommit, 0), None);
    t.votes(Prevote, 0, &b.id, &[1]);
    t.assert_precommit(0, &b.id, 0, Some(&b));
    assert_eq!(t.rs().height, 1);
    t.votes(Precommit, 0, &b.id, &[1]);
    assert_eq!(t.rs().height, 2);
    assert_eq!(t.committed, [b.id]);
}

/// TestStateLockNoPOL: without +2/3 for something else, the lock stays.
#[test]
fn a_lock_survives_rounds_without_a_polka() {
    let mut t = Net::new(2);
    t.start_round(0);
    let b = t.proposed();
    let other = t.block(9);
    t.votes(Prevote, 0, &b.id, &[1]);
    t.assert_precommit(0, &b.id, 0, Some(&b));
    t.votes(Precommit, 0, &other.id, &[1]);
    t.fire(PrecommitWait);

    // Round 1: validator 1 should propose and does not.
    assert_eq!((t.rs().round, t.rs().proposal_block.is_none()), (1, true));
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(b.id.clone()));
    t.votes(Prevote, 1, &other.id, &[1]);
    t.fire(PrevoteWait);
    t.assert_precommit(1, &nil(), 0, Some(&b));
    t.votes(Precommit, 1, &other.id, &[1]);
    t.fire(PrecommitWait);

    // Round 2: we propose the locked block again.
    assert_eq!(t.rs().round, 2);
    assert_eq!(t.proposed().id, b.id);
    assert_eq!(t.own(Prevote, 2), Some(b.id.clone()));
    t.votes(Prevote, 2, &other.id, &[1]);
    t.fire(PrevoteWait);
    t.assert_precommit(2, &nil(), 0, Some(&b));
    t.votes(Precommit, 2, &other.id, &[1]);
    t.fire(PrecommitWait);

    // Round 3: a different proposal does not get our prevote.
    t.propose(1, 3, -1, &other);
    assert_eq!(t.own(Prevote, 3), Some(b.id.clone()));
    t.votes(Prevote, 3, &other.id, &[1]);
    t.fire(PrevoteWait);
    t.assert_precommit(3, &nil(), 0, Some(&b));
}

/// Round 0 of the lock tests: we lock `b`, the rest precommit nil.
fn locked_in_round_0() -> (Net, FullBlock) {
    let mut t = Net::new(4);
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &ALL);
    t.assert_precommit(0, &b.id, 0, Some(&b));
    t.votes(Precommit, 0, &nil(), &ALL);
    t.fire(PrecommitWait);
    assert_eq!(t.rs().round, 1);
    (t, b)
}

/// TestStateLockPOLRelock.
#[test]
fn a_newer_polka_moves_the_lock() {
    let (mut t, b) = locked_in_round_0();
    let c = t.block(1);
    t.propose(1, 1, -1, &c);
    assert_eq!(t.own(Prevote, 1), Some(b.id));
    t.votes(Prevote, 1, &c.id, &ALL);
    t.assert_precommit(1, &c.id, 1, Some(&c));
    t.votes(Precommit, 1, &c.id, &[1, 2]);
    assert_eq!(t.committed, [c.id]);
    assert_eq!((t.rs().height, t.rs().round), (2, 0));
}

/// TestStateLockPOLUnlock.
#[test]
fn a_nil_polka_unlocks() {
    let (mut t, b) = locked_in_round_0();
    let c = t.block(1);
    t.propose(1, 1, -1, &c);
    assert_eq!(t.own(Prevote, 1), Some(b.id));
    t.votes(Prevote, 1, &nil(), &ALL);
    assert!(t.saw(&Event::Unlock {
        height: 1,
        round: 1
    }));
    t.assert_precommit(1, &nil(), -1, None);
    t.votes(Precommit, 1, &nil(), &[1, 2]);
    t.fire(PrecommitWait);
    assert_eq!(t.rs().round, 2);
}

/// TestStateLockPOLUnlockOnUnknownBlock.
#[test]
fn a_polka_for_an_unknown_block_unlocks_and_fetches_it() {
    let (mut t, a) = locked_in_round_0();
    let b = t.block(1);
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(a.id));
    t.votes(Prevote, 1, &b.id, &ALL);
    // The proposal may still come.
    t.fire(PrevoteWait);
    t.assert_precommit(1, &nil(), -1, None);
    assert_eq!(
        t.rs().proposal_block_parts.as_ref().unwrap().header(),
        &b.id.parts
    );
    t.propose(1, 1, -1, &b);
    t.votes(Precommit, 1, &nil(), &ALL);
    t.fire(PrecommitWait);

    let c = t.block(2);
    t.propose(2, 2, -1, &c);
    assert_eq!(t.own(Prevote, 2), Some(c.id.clone()));
    t.votes(Prevote, 2, &c.id, &ALL);
    t.assert_precommit(2, &c.id, 2, Some(&c));
}

/// TestStateLockPOLSafety1: prevotes older than the lock change nothing.
#[test]
fn an_older_polka_does_not_unlock() {
    let mut t = Net::new(4);
    t.start_round(0);
    let a = t.proposed();
    let hidden: Vec<_> =
        ALL.iter().map(|&i| t.sign(i, Prevote, 0, &a.id)).collect();
    t.votes(Precommit, 0, &nil(), &ALL);
    assert_eq!(t.own(Precommit, 0), Some(nil()));
    t.fire(PrecommitWait);

    let b = t.block(1);
    assert!(t.rs().locked_block.is_none());
    t.propose(1, 1, -1, &b);
    assert_eq!(t.own(Prevote, 1), Some(b.id.clone()));
    t.votes(Prevote, 1, &b.id, &ALL);
    t.assert_precommit(1, &b.id, 1, Some(&b));
    t.votes(Precommit, 1, &nil(), &ALL);
    t.fire(PrecommitWait);
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 2), Some(b.id.clone()));

    t.events.clear();
    for vote in hidden {
        t.vote(vote);
    }
    assert!(!t
        .events
        .iter()
        .any(|e| matches!(e, Event::NewRoundStep { .. })));
    assert_eq!(t.rs().locked_block.as_ref().unwrap().id, b.id);
}

/// TestStateLockPOLSafety2: a proposal with an older polka does not unlock.
#[test]
fn a_proposal_with_an_older_polka_does_not_unlock() {
    let mut t = Net::new(4);
    let (b0, b1) = (t.block(0), t.block(1));
    let polka0: Vec<_> =
        ALL.iter().map(|&i| t.sign(i, Prevote, 0, &b0.id)).collect();
    t.start_round(1);
    t.propose(1, 1, -1, &b1);
    t.votes(Prevote, 1, &b1.id, &ALL);
    t.assert_precommit(1, &b1.id, 1, Some(&b1));
    t.votes(Precommit, 1, &nil(), &[1, 3]);
    t.votes(Precommit, 1, &b1.id, &[2]);
    t.fire(PrecommitWait);

    t.propose(2, 2, 0, &b0);
    assert_eq!(t.rs().step, Propose, "the polka is still missing");
    t.events.clear();
    for vote in polka0 {
        t.vote(vote);
    }
    assert!(!t.saw(&Event::Unlock {
        height: 1,
        round: 2
    }));
    assert_eq!(t.own(Prevote, 2), Some(b1.id));
}

/// TestProposeValidBlock.
#[test]
fn a_valid_block_is_proposed_again_after_unlocking() {
    let (mut t, b) = locked_in_round_0();
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(b.id.clone()));
    t.votes(Prevote, 1, &nil(), &ALL);
    t.assert_precommit(1, &nil(), -1, None);
    // The others are two rounds ahead.
    t.votes(Precommit, 3, &nil(), &ALL);
    assert_eq!(t.rs().round, 3);
    t.fire(PrecommitWait);

    let rs = t.rs();
    assert_eq!((rs.round, t.proposer()), (4, 0));
    let proposal = rs.proposal.as_ref().unwrap();
    assert_eq!(proposal.block_id, b.id);
    assert_eq!((proposal.pol_round, rs.valid_round), (0, 0));
    assert_eq!(rs.valid_block.as_ref().unwrap().id, b.id);
}

/// TestSetValidBlockOnDelayedPrevote.
#[test]
fn a_late_prevote_sets_the_valid_block() {
    let mut t = Net::new(4);
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &[1]);
    t.votes(Prevote, 0, &nil(), &[2]);
    t.fire(PrevoteWait);
    t.assert_precommit(0, &nil(), -1, None);
    assert_eq!(
        (t.rs().valid_round, t.rs().valid_block.is_none()),
        (-1, true)
    );
    t.votes(Prevote, 0, &b.id, &[3]);
    assert!(t.saw(&Event::ValidBlock {
        height: 1,
        round: 0
    }));
    assert_eq!(t.rs().valid_round, 0);
    assert_eq!(t.rs().valid_block.as_ref().unwrap().id, b.id);
}

/// TestSetValidBlockOnDelayedProposal.
#[test]
fn a_late_proposal_sets_the_valid_block() {
    let mut t = Net::new(4);
    t.start_round(1);
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(nil()));
    let b = t.block(1);
    t.votes(Prevote, 1, &b.id, &ALL);
    assert!(t.saw(&Event::ValidBlock {
        height: 1,
        round: 1
    }));
    t.fire(PrevoteWait);
    t.assert_precommit(1, &nil(), -1, None);
    t.propose(1, 1, -1, &b);
    assert_eq!(t.rs().valid_round, 1);
    assert_eq!(t.rs().valid_block.as_ref().unwrap().id, b.id);
}

/// TestVoteExtensionEnableHeight and TestExtendVoteCalledWhenEnabled.
#[test]
fn vote_extensions_follow_the_enable_height() {
    // (enable height, votes carry one, we extend, app asked, block commits)
    for (enable, present, extends, asked, commits) in [
        (0, true, false, 0, false),
        (0, false, false, 0, true),
        (1, true, true, 2, true),
        (1, false, true, 0, false),
        (2, false, false, 0, true),
    ] {
        let mut t = Net::with(3, |_, state| {
            state.vote_extensions_enable_height = enable
        });
        t.start_round(0);
        let b = t.proposed();
        t.votes(Prevote, 0, &b.id, &[1, 2]);
        assert_eq!(t.extended > 0, extends, "enable {enable}");
        for i in [1, 2] {
            let vote = t.sign_ext(i, Precommit, 0, &b.id, present);
            t.vote(vote);
        }
        assert_eq!(t.verified, asked, "enable {enable}, present {present}");
        assert_eq!(
            t.committed.len(),
            usize::from(commits),
            "enable {enable}, present {present}"
        );
    }
}

/// TestPrepareProposalReceivesVoteExtensions, first half.
#[test]
fn the_next_proposer_gets_the_extensions() {
    let mut t = Net::with(1, |_, state| state.vote_extensions_enable_height = 1);
    t.hold_commit = true;
    t.start_round(0);
    t.commit();
    assert_eq!(t.rs().height, 2);
    let commit = t.last_commits.last().unwrap().as_ref().unwrap();
    assert_eq!(commit.height, 1);
    assert!(!commit.signatures[0].extension.is_empty());
    assert!(t.last_commits[0].is_none(), "none at the initial height");
}

#[test]
fn a_refused_extension_drops_the_vote() {
    let mut t = Net::with(4, |_, state| state.vote_extensions_enable_height = 1);
    t.accept_extensions = false;
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &ALL);
    t.votes(Precommit, 0, &b.id, &ALL);
    assert_eq!((t.verified, t.committed.len()), (3, 0));
    // A forged vote never reaches the application.
    let mut forged = t.sign_ext(1, Precommit, 1, &b.id, true);
    forged.round = 2;
    t.vote(forged);
    assert_eq!(t.verified, 3);
}

/// TestStateDoesntCrashOnInvalidVote, and other votes that change nothing.
#[test]
fn invalid_votes_are_rejected() {
    for enable in [0, 1] {
        let mut t = Net::with(2, |_, state| {
            state.vote_extensions_enable_height = enable
        });
        t.start_round(0);
        let b = t.proposed();
        for spoil in [
            |v: &mut Vote| v.validator_index = 2,
            |v: &mut Vote| v.validator_index = -1,
            |v: &mut Vote| v.validator_index = 0,
            |v: &mut Vote| v.round = 7,
        ] {
            let mut vote = t.sign_ext(1, Precommit, 0, &b.id, enable == 1);
            spoil(&mut vote);
            t.events.clear();
            t.vote(vote);
            assert!(matches!(
                t.events[..],
                [Event::Rejected {
                    reason: Reject::Vote(_),
                    ..
                }]
            ));
        }
        for height in [0, 2, i64::MAX] {
            let vote = Vote {
                height,
                ..t.sign(1, Precommit, 0, &b.id)
            };
            t.events.clear();
            t.vote(vote);
            assert!(t.events.is_empty());
        }
    }
}

/// TestWaitingTimeoutOnNilPolka.
#[test]
fn nil_precommits_wait_for_the_timeout() {
    let mut t = Net::new(4);
    t.start_round(0);
    t.votes(Precommit, 0, &nil(), &ALL);
    assert_eq!(t.rs().round, 0);
    t.fire(PrecommitWait);
    assert_eq!(t.rs().round, 1);
}

/// TestWaitingTimeoutProposeOnNewRound.
#[test]
fn prevotes_from_a_later_round_skip_to_it() {
    let mut t = Net::new(4);
    t.start_round(0);
    t.votes(Prevote, 1, &nil(), &ALL);
    assert_eq!((t.rs().round, t.rs().step), (1, Propose));
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(nil()));
}

/// TestRoundSkipOnNilPolkaFromHigherRound.
#[test]
fn precommits_from_a_later_round_skip_to_it() {
    let mut t = Net::new(4);
    t.start_round(0);
    t.votes(Precommit, 1, &nil(), &ALL);
    assert_eq!(t.rs().round, 1);
    t.assert_precommit(1, &nil(), -1, None);
    t.fire(PrecommitWait);
    assert_eq!(t.rs().round, 2);
}

/// TestWaitTimeoutProposeOnNilPolkaForTheCurrentRound.
#[test]
fn a_nil_polka_does_not_cut_the_propose_step_short() {
    let mut t = Net::new(4);
    t.start_round(1);
    t.votes(Prevote, 1, &nil(), &ALL);
    assert_eq!(t.rs().step, Propose);
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(nil()));
}

/// TestEmitNewValidBlockEventOnCommitWithoutBlock, TestCommitFromPreviousRound.
#[test]
fn a_commit_can_come_before_its_block_or_from_an_older_round() {
    for commit_round in [1, 0] {
        let mut t = Net::new(4);
        let b = t.block(1);
        t.start_round(1);
        t.votes(Precommit, commit_round, &b.id, &ALL);
        assert!(t.saw(&Event::ValidBlock {
            height: 1,
            round: 1
        }));
        let rs = t.rs();
        assert_eq!((rs.step, rs.commit_round), (Commit, commit_round));
        assert!(rs.proposal_block.is_none());
        assert_eq!(
            rs.proposal_block_parts.as_ref().unwrap().header(),
            &b.id.parts
        );
        t.parts(1, &b);
        assert_eq!(t.committed, [b.id]);
        assert_eq!(t.rs().height, 2);
    }
}

/// TestStartNextHeightCorrectlyAfterTimeout, TestStateHalt1.
#[test]
fn a_late_precommit_commits_the_older_round() {
    let mut t = Net::with(4, |config, _| config.skip_timeout_commit = false);
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &ALL);
    t.votes(Precommit, 0, &nil(), &[1]);
    t.votes(Precommit, 0, &b.id, &[2]);
    t.fire(PrecommitWait);
    assert_eq!((t.rs().height, t.rs().round), (1, 1));
    t.fire(Propose);
    assert_eq!(t.own(Prevote, 1), Some(b.id.clone()));
    t.votes(Precommit, 0, &b.id, &[3]);
    assert_eq!(t.committed, [b.id]);
    assert_eq!((t.rs().height, t.rs().step), (2, NewHeight));
    t.fire(NewHeight);
    assert_eq!((t.rs().round, t.rs().step), (0, Propose));
    assert!(!t.rs().triggered_timeout_precommit);
}

/// The last part comes after +2/3 prevotes: we still prevote, then precommit.
#[test]
fn a_late_block_gets_our_prevote_and_our_precommit() {
    let mut t = Net::new(4);
    let b = t.block(1);
    t.start_round(1);
    t.votes(Prevote, 1, &b.id, &ALL);
    assert_eq!((t.rs().step, t.own(Prevote, 1)), (Propose, None));
    t.propose(1, 1, -1, &b);
    assert_eq!(t.own(Prevote, 1), Some(b.id.clone()));
    t.assert_precommit(1, &b.id, 1, Some(&b));
}

/// TestResetTimeoutPrecommitUponNewHeight: also, a proposal that comes during
/// the commit wait ends it.
#[test]
fn a_new_height_starts_clean_and_takes_an_early_proposal() {
    let mut t = Net::with(4, |config, _| config.skip_timeout_commit = false);
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &ALL);
    t.votes(Precommit, 0, &nil(), &[1]);
    t.votes(Precommit, 0, &b.id, &[2, 3]);
    assert_eq!((t.rs().height, t.rs().step), (2, NewHeight));
    let c = t.block(1);
    t.propose(1, 0, -1, &c);
    assert_eq!(t.rs().step, Step::Prevote);
    assert!(!t.rs().triggered_timeout_precommit);
    assert_eq!(t.own(Prevote, 0), Some(c.id));
}

/// Late precommits join the last commit, and the last one ends the wait.
#[test]
fn all_precommits_skip_the_commit_wait() {
    for skip in [true, false] {
        let mut t = Net::with(4, |config, _| config.skip_timeout_commit = skip);
        t.start_round(0);
        let b = t.proposed();
        t.votes(Prevote, 0, &b.id, &ALL);
        t.votes(Precommit, 0, &b.id, &[1, 2]);
        assert_eq!((t.rs().height, t.rs().step), (2, NewHeight));
        t.height = 1;
        t.votes(Precommit, 0, &b.id, &[3]);
        assert!(t.rs().last_commit.as_ref().unwrap().has_all());
        assert_eq!(t.rs().step, if skip { Propose } else { NewHeight });
    }
}

#[test]
fn votes_during_the_commit_count_and_other_inputs_wait() {
    let mut t = Net::new(4);
    t.hold_commit = true;
    t.start_round(0);
    let b = t.proposed();
    t.votes(Prevote, 0, &b.id, &ALL);
    t.votes(Precommit, 0, &b.id, &[1, 2]);
    assert_eq!(t.rs().step, Commit);
    t.votes(Prevote, 1, &nil(), &ALL);
    assert_eq!((t.rs().round, t.rs().step), (0, Commit));
    t.votes(Precommit, 0, &b.id, &[3]);
    t.commit();
    assert_eq!(
        (t.rs().height, t.rs().step),
        (2, Propose),
        "all in: no commit wait"
    );
}

/// TestStateOutputsBlockPartsStats, TestStateOutputVoteStats.
#[test]
fn only_new_messages_count_for_a_peer() {
    let mut t = Net::new(2);
    t.start_round(1);
    let b = t.sized_block(1, 2 * BLOCK_PART_SIZE as usize);
    let parts = |t: &Net| {
        t.events
            .iter()
            .filter(|e| matches!(e, Event::PartAdded { .. }))
            .count()
    };
    let votes = |t: &Net| {
        t.events
            .iter()
            .filter(|e| matches!(e, Event::VoteAdded { .. }))
            .count()
    };
    t.part(1, &b, 0);
    assert_eq!(parts(&t), 0, "nothing expected yet");
    let proposal = t.sign_proposal(1, 1, -1, &b);
    t.input(Input::Proposal {
        proposal,
        peer: Some("peer".into()),
    });
    t.part(1, &b, 0);
    t.part(1, &b, 0);
    t.part(0, &b, 0);
    t.height = 3;
    t.part(1, &b, 1);
    assert_eq!(parts(&t), 1);
    t.height = 1;

    let vote = t.sign(1, Precommit, 0, &b.id);
    t.vote(vote.clone());
    t.vote(vote);
    assert_eq!(votes(&t), 1);
}

/// TestNextHeightStartTime.
#[test]
fn the_commit_wait_counts_from_the_decision() {
    for (wait, millis) in [(None, 1000), (Some(0), 0), (Some(400), 400)] {
        let mut t = Net::with(1, |config, state| {
            config.timeout_commit = Duration::from_secs(1);
            config.skip_timeout_commit = false;
            state.next_block_commit_wait = wait.map(Duration::from_millis);
        });
        t.hold_commit = true;
        t.start_round(0);
        let decided = t.now;
        t.now = plus(t.now, Duration::from_millis(300));
        t.commit();
        assert_eq!(
            t.rs().start_time,
            plus(decided, Duration::from_millis(millis))
        );
        let left = Duration::from_millis(millis)
            .saturating_sub(Duration::from_millis(300));
        assert_eq!(t.timer.unwrap().duration, left);
    }
}

/// TestMempoolNoProgressUntilTxsAvailable.
#[test]
fn without_empty_blocks_a_round_waits_for_transactions() {
    let mut t = Net::with(1, |config, _| config.create_empty_blocks = false);
    t.start_round(0);
    // Height 1 signs the genesis app hash. Then nothing is due.
    assert_eq!((t.rs().height, t.rs().step), (2, NewRound));
    assert_eq!(t.committed.len(), 1);
    t.app_hash = vec![7; 32].into();
    t.input(Input::TxsAvailable);
    // Transactions, and one more block for the new app hash.
    assert_eq!(t.committed.len(), 3);
    assert_eq!((t.rs().height, t.rs().step), (4, NewRound));
}

/// TestMempoolProgressAfterCreateEmptyBlocksInterval.
#[test]
fn empty_blocks_can_come_at_an_interval() {
    let interval = Duration::from_secs(5);
    let mut t = Net::with(1, |config, _| {
        config.create_empty_blocks_interval = interval
    });
    t.start_round(0);
    assert_eq!(t.committed.len(), 1);
    assert_eq!(t.timer.unwrap().duration, interval);
    t.fire(NewRound);
    assert_eq!(t.committed.len(), 2);
}

#[test]
fn transactions_during_the_commit_wait_or_the_commit_are_remembered() {
    let config = |config: &mut Config, _: &mut ChainState| {
        config.create_empty_blocks = false;
        config.skip_timeout_commit = false;
    };
    for during_commit in [false, true] {
        let mut t = Net::with(1, config);
        t.hold_commit = true;
        t.start_round(0);
        if during_commit {
            t.input(Input::TxsAvailable);
        }
        t.commit();
        assert_eq!(t.rs().step, NewHeight);
        if !during_commit {
            t.input(Input::TxsAvailable);
        }
        // Go's ticker lets this later step replace the NewHeight timer.
        t.fire(NewRound);
        assert_eq!((t.rs().height, t.rs().step), (2, Commit));
    }
}

#[test]
fn proposals_are_checked() {
    let mut t = Net::new(4);
    t.start_round(1);
    let b = t.block(1);
    let good = t.sign_proposal(1, 1, -1, &b);
    let wrong_key = t.sign_proposal(2, 1, -1, &b);
    let ahead = t.sign_proposal(1, 1, 1, &b);
    let below = t.sign_proposal(1, 1, -2, &b);
    for (proposal, reason) in [
        (wrong_key, Reject::ProposalSignature),
        (ahead, Reject::ProposalPolRound),
        (below, Reject::ProposalPolRound),
    ] {
        t.events.clear();
        t.input(Input::Proposal {
            proposal,
            peer: None,
        });
        assert_eq!(t.events, [Event::Rejected { peer: None, reason }]);
    }
    for (height, round) in [(1, 0), (1, 2), (2, 1)] {
        let mut proposal = good.clone();
        (proposal.height, proposal.round) = (height, round);
        t.input(Input::Proposal {
            proposal,
            peer: None,
        });
        assert!(t.rs().proposal.is_none());
    }
    t.input(Input::Proposal {
        proposal: good,
        peer: None,
    });
    assert!(t.rs().proposal.is_some());
}

/// The answer may be late: by a round, or after our precommit.
#[test]
fn a_stale_proposal_check_signs_nothing() {
    let mut t = Net::new(4);
    t.hold_check = true;
    t.start_round(0);
    let b = t.proposed();
    assert_eq!((t.rs().step, t.own(Prevote, 0)), (Step::Prevote, None));
    t.votes(Prevote, 0, &b.id, &ALL);
    t.assert_precommit(0, &b.id, 0, Some(&b));
    t.signed.clear();
    t.input(Input::ProposalChecked {
        height: 1,
        round: 0,
        accepted: true,
    });
    assert!(t.signed.is_empty());
    t.votes(Precommit, 0, &nil(), &ALL);
    t.fire(PrecommitWait);
    t.signed.clear();
    t.input(Input::ProposalChecked {
        height: 1,
        round: 0,
        accepted: true,
    });
    assert!(t.signed.is_empty());
}

/// TestByzantinePrevoteEquivocation, for one node.
#[test]
fn conflicting_votes_are_reported_and_a_claimed_majority_counts() {
    let mut t = Net::new(4);
    t.start_round(0);
    let b = t.proposed();
    let other = t.block(9);
    t.votes(Prevote, 0, &other.id, &[1]);
    t.votes(Prevote, 0, &b.id, &[1]);
    assert_eq!(t.conflicts, 1);
    t.votes(Prevote, 0, &b.id, &[2]);
    assert_eq!(t.own(Precommit, 0), None);
    let claim = |id: &BlockId| Input::PeerMaj23 {
        height: 1,
        round: 0,
        vote_type: Prevote,
        block_id: id.clone(),
        peer: "peer".into(),
    };
    t.input(claim(&b.id));
    t.votes(Prevote, 0, &b.id, &[1]);
    assert_eq!(t.conflicts, 2);
    t.assert_precommit(0, &b.id, 0, Some(&b));
    t.events.clear();
    t.input(claim(&other.id));
    assert!(matches!(
        t.events[..],
        [Event::Rejected {
            reason: Reject::PeerMaj23,
            ..
        }]
    ));
}

#[test]
fn votes_are_later_than_the_block() {
    let mut t = Net::new(2);
    t.start_round(1);
    let b = t.block(1);
    t.now = b.block.header.time;
    t.propose(1, 1, -1, &b);
    let vote = t.signed.last().unwrap();
    assert_eq!(vote.timestamp, plus(t.now, Duration::from_millis(1)));
}

#[test]
fn timeouts_grow_by_round_and_old_ones_do_nothing() {
    let mut t = Net::new(4);
    t.start_round(3);
    let Timeout { duration, .. } = t.timer.unwrap();
    assert_eq!(duration, Duration::from_millis(40 + 3));
    for (height, round, step) in [
        (2, 3, Propose),
        (1, 2, PrecommitWait),
        (1, 3, NewRound),
        (0, 9, Propose),
    ] {
        t.events.clear();
        t.input(Input::Timeout(Timeout {
            duration,
            height,
            round,
            step,
        }));
        assert!(t.events.is_empty());
    }
    let at = |height, round, step| Timeout {
        duration,
        height,
        round,
        step,
    };
    assert!(at(1, 0, PREVOTE_STEP).replaces(&at(1, 0, Propose)));
    assert!(!at(1, 0, Propose).replaces(&at(1, 0, Propose)));
    assert!(!at(1, 0, PrecommitWait).replaces(&at(1, 1, NewRound)));
    assert!(at(2, 0, NewHeight).replaces(&at(1, 1, PrecommitWait)));
}
const PREVOTE_STEP: Step = Step::Prevote;

#[test]
fn a_restart_needs_the_last_commit() {
    let t = Net::new(1);
    let mut state = t.m.chain_state().clone();
    state.last_block_height = 3;
    let new = Machine::new(t.m.config.clone(), state, None, None, t.now);
    assert!(new.is_err());
}
