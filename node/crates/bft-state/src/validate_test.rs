use nibiru_bft_types::*;

use crate::testutil::Chain;
use crate::validate_block;

fn chain(blocks: usize) -> Chain {
    let mut chain = Chain::new(1);
    for _ in 0..blocks {
        chain.next(None, None);
    }
    chain
}

#[test]
fn accepts_what_the_chain_proposes() {
    for blocks in [0, 1, 4] {
        let chain = chain(blocks);
        validate_block(&chain.state, &chain.propose(), None, true).unwrap();
    }
}

/// Every header field that depends on the state, wrong one at a time.
#[test]
fn rejects_each_wrong_header_field() {
    let hash = || Bytes::from(vec![7; 32]);
    let cases: [(&str, &dyn Fn(&mut Header)); 12] = [
        ("version", &|h| h.version.app += 1),
        ("chain", &|h| h.chain_id = "other".into()),
        ("height", &|h| h.height += 1),
        ("last block", &|h| h.last_block_id.hash = hash()),
        ("app hash", &|h| h.app_hash = hash()),
        ("params", &|h| h.consensus_hash = hash()),
        ("results", &|h| h.last_results_hash = hash()),
        ("validators", &|h| h.validators_hash = hash()),
        ("next validators", &|h| h.next_validators_hash = hash()),
        ("proposer", &|h| {
            h.proposer_address = Bytes::from(vec![7; 20])
        }),
        ("time after median", &|h| {
            h.time = Time::new(h.time.seconds() + 1, 0).unwrap()
        }),
        ("time not after last", &|h| {
            h.time = Time::new(h.time.seconds() - 1, 0).unwrap()
        }),
    ];
    let chain = chain(2);
    for (name, change) in cases {
        let mut block = chain.propose();
        change(&mut block.header);
        assert!(
            validate_block(&chain.state, &block, None, true).is_err(),
            "{name}"
        );
    }
}

#[test]
fn checks_the_last_commit_unless_told_not_to() {
    let chain = chain(2);
    let good = chain.propose();
    let mut commit = good.last_commit.clone();
    let mut signature = commit.signatures[0].signature.to_vec();
    signature[0] ^= 1;
    commit.signatures[0].signature = signature.into();
    let proposer = good.header.proposer_address.clone();
    let bad = chain
        .state
        .make_block(3, good.txs, commit, vec![], proposer)
        .unwrap();
    assert!(validate_block(&chain.state, &bad, None, true).is_err());
    validate_block(&chain.state, &bad, None, false).unwrap();
}

#[test]
fn limits_block_time_only_when_asked() {
    let chain = chain(1);
    let block = chain.propose();
    let time = block.header.time;
    assert!(validate_block(&chain.state, &block, Some(time), true).is_err());
    let later = Time::new(time.seconds() + 1, 0).unwrap();
    validate_block(&chain.state, &block, Some(later), true).unwrap();
}

/// Go proposers without the stricter median rule count votes for nil too.
#[test]
fn accepts_the_older_median() {
    let mut chain = chain(1);
    chain.next(None, None);
    let good = chain.propose();
    let old =
        median_time_legacy(&good.last_commit, &chain.state.last_validators)
            .unwrap();
    let new =
        median_time(&good.last_commit, &chain.state.last_validators).unwrap();
    assert_ne!(old, new, "an exact half separates the two rules");
    for time in [old, new] {
        let mut block = good.clone();
        block.header.time = time;
        validate_block(&chain.state, &block, None, true).unwrap();
    }
}
