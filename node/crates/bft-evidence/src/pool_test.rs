use super::*;
use crate::testutil::{chain, evidence};

fn pending(pool: &Pool) -> Vec<Evidence> {
    pool.pending(-1).0
}

#[test]
fn lists_the_oldest_first_and_up_to_a_size() {
    let chain = chain();
    let pool = chain.pool("pool");
    let late = evidence(&chain, "votes_precommits");
    let light = evidence(&chain, "light_made_up_state");
    let early = evidence(&chain, "votes_first_height");
    for ev in [&late, &light, &early, &late] {
        pool.add(ev.clone()).unwrap();
    }
    let all = vec![early.clone(), light, late];
    let size = evidence_size(&all);
    assert_eq!(pool.pending(-1), (all.clone(), size));
    assert_eq!(pool.pending(size), (all.clone(), size));
    assert_eq!(pool.pending(size - 1).0, all[..2]);
    let first = evidence_size(&all[..1]);
    assert_eq!(pool.pending(first), (vec![early], first));
    assert_eq!(pool.pending(first - 1), (vec![], 0));
}

#[test]
fn keeps_pending_and_committed_evidence_across_a_restart() {
    let chain = chain();
    let pool = chain.pool("pool");
    let waiting = evidence(&chain, "votes_prevotes");
    let committed = evidence(&chain, "votes_precommits");
    // This node never saw this one before the block that has it.
    let unseen = evidence(&chain, "light_two_blocks");
    pool.add(waiting.clone()).unwrap();
    pool.add(committed.clone()).unwrap();
    pool.update(&chain.state, &[committed.clone(), unseen.clone()]);
    drop(pool);

    let pool = chain.pool("pool");
    assert_eq!(pending(&pool), std::slice::from_ref(&waiting));
    for ev in [committed, unseen] {
        // A peer may be behind, but a block may not have it again.
        pool.add(ev.clone()).unwrap();
        assert!(pool.check(&[ev]).is_err());
    }
    assert_eq!(pending(&pool), [waiting]);
}

#[test]
fn drops_expired_evidence() {
    let chain = chain();
    let pool = chain.pool("pool");
    let old = evidence(&chain, "votes_prevotes");
    let recent = evidence(&chain, "votes_last_height");
    pool.add(old.clone()).unwrap();
    pool.add(recent.clone()).unwrap();
    let mut state = chain.state.clone();
    state.consensus_params.evidence.max_age_num_blocks = 5;
    state.consensus_params.evidence.max_age_nanos = 1;
    pool.update(&state, &[]);
    assert_eq!(pending(&pool), [recent]);
    assert!(pool.add(old).is_err());
}

#[test]
fn a_block_may_not_list_evidence_twice() {
    let chain = chain();
    let pool = chain.pool("pool");
    let votes = evidence(&chain, "votes_prevotes");
    let light = evidence(&chain, "light_two_blocks");
    pool.check(&[votes.clone(), light.clone()]).unwrap();
    // The check keeps what it verified.
    assert_eq!(pending(&pool), [votes.clone(), light.clone()]);
    pool.check(&[light.clone(), votes.clone()]).unwrap();
    assert!(pool.check(&[votes.clone(), votes]).is_err());
    assert!(pool.check(&[light.clone(), light]).is_err());
}

#[test]
fn makes_evidence_of_reported_votes_after_their_block() {
    let chain = chain();
    let pool = chain.pool("pool");
    let expected =
        ["votes_prevotes", "votes_last_height"].map(|n| evidence(&chain, n));
    for ev in &expected {
        let Evidence::DuplicateVote(ev) = ev else {
            unreachable!()
        };
        // Either order gives the same evidence.
        pool.report_conflicting_votes(ev.vote_a.clone(), ev.vote_b.clone());
        pool.report_conflicting_votes(ev.vote_b.clone(), ev.vote_a.clone());
        let mut future = (ev.vote_a.clone(), ev.vote_b.clone());
        (future.0.height, future.1.height) = (99, 99);
        pool.report_conflicting_votes(future.0, future.1);
    }
    assert!(pending(&pool).is_empty());
    pool.update(&chain.state, &[]);
    assert_eq!(pending(&pool), expected);
}
