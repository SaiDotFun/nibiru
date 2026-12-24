use nibiru_bft_types::proto::types as pb;
use nibiru_bft_types::*;

use super::*;
use crate::testutil::{Chain, Made};

fn save(store: &Store, made: &Made, state: &State) {
    store
        .save_block(&made.block, &made.parts, &made.seen, false)
        .unwrap();
    store
        .save_results(made.block.header.height, &made.results)
        .unwrap();
    store.save_state(state).unwrap();
}

fn block_params(max_gas: i64) -> pb::ConsensusParams {
    let block = Some(pb::BlockParams {
        max_bytes: 1 << 20,
        max_gas,
    });
    pb::ConsensusParams {
        block,
        ..Default::default()
    }
}

/// Saves 12 blocks from `initial`, reopens the file, and compares every height.
/// Power changes at the fourth block and the parameters at the sixth.
fn round_trip(initial: i64) {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("bft.redb");
    let mut chain = Chain::new(initial);
    let store = Store::open(&path).unwrap();
    assert_eq!((store.base().unwrap(), store.height().unwrap()), (0, 0));
    assert!(store.state().unwrap().is_none());
    store.save_state(&chain.state).unwrap();
    assert_eq!(
        store.validators(initial).unwrap().unwrap(),
        chain.state.validators
    );
    assert_eq!(
        store.validators(initial + 1).unwrap().unwrap(),
        chain.state.next_validators
    );
    assert_eq!(
        store.consensus_params(initial).unwrap().unwrap(),
        chain.state.consensus_params
    );

    let mut all = Vec::new();
    for i in 0..12 {
        let before = chain.state.clone();
        let made = chain
            .next((i == 3).then_some(25), (i == 5).then(|| block_params(77)));
        save(&store, &made, &chain.state);
        all.push((before, made));
    }
    drop(store);

    let store = Store::open(&path).unwrap();
    let last = initial + 11;
    assert_eq!(
        (store.base().unwrap(), store.height().unwrap()),
        (initial, last)
    );
    assert_eq!(store.state().unwrap().unwrap(), chain.state);
    for (before, made) in &all {
        let height = made.block.header.height;
        assert_eq!(store.block(height).unwrap().as_ref(), Some(&made.block));
        assert_eq!(store.meta(height).unwrap().unwrap().block_id, made.id);
        assert_eq!(store.height_of(&made.id.hash).unwrap(), Some(height));
        assert_eq!(
            store.seen_commit(height).unwrap().unwrap(),
            made.seen.to_commit()
        );
        assert_eq!(store.results(height).unwrap().as_ref(), Some(&made.results));
        assert_eq!(
            store.part(height, 0).unwrap().as_ref(),
            made.parts.part(0).map(|p| &**p)
        );
        assert_eq!(store.part(height, 9).unwrap(), None);
        assert_eq!(
            store.validators(height).unwrap().unwrap(),
            before.validators
        );
        assert_eq!(
            store.consensus_params(height).unwrap().unwrap(),
            before.consensus_params
        );
        if height < last {
            assert_eq!(
                store.commit(height).unwrap().unwrap(),
                made.seen.to_commit()
            );
        }
    }
    let state = &chain.state;
    assert_eq!(
        store.validators(last + 1).unwrap().unwrap(),
        state.validators
    );
    assert_eq!(
        store.validators(last + 2).unwrap().unwrap(),
        state.next_validators
    );
    assert!(store.validators(last + 3).unwrap().is_none());
    assert!(store.validators(initial - 1).unwrap().is_none());
    assert!(store.consensus_params(last + 2).unwrap().is_none());
    assert!(store.block(last + 1).unwrap().is_none());
}

#[test]
fn keeps_everything_across_a_restart() {
    round_trip(1);
    // Crosses a validator checkpoint.
    round_trip(CHECKPOINT - 6);
}

#[test]
fn refuses_gaps_and_commits_for_another_block() {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let mut chain = Chain::new(1);
    let made: Vec<_> = (0..3).map(|_| chain.next(None, None)).collect();
    let save = |i: usize, seen: &ExtendedCommit| {
        store.save_block(&made[i].block, &made[i].parts, seen, false)
    };
    assert!(save(0, &made[1].seen).is_err());
    assert_eq!(store.height().unwrap(), 0);
    save(0, &made[0].seen).unwrap();
    assert!(save(2, &made[2].seen).is_err(), "gap");
    assert!(save(0, &made[0].seen).is_err(), "already saved");
    let empty = PartSet::from_header(made[1].id.parts.clone()).unwrap();
    assert!(store
        .save_block(&made[1].block, &empty, &made[1].seen, false)
        .is_err());
    assert_eq!(store.height().unwrap(), 1);
}

#[test]
fn prunes_blocks_but_keeps_what_evidence_needs() {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let mut chain = Chain::new(1);
    chain.state.consensus_params.evidence.max_age_num_blocks = 4;
    chain.state.consensus_params.evidence.max_age_nanos = 1;
    store.save_state(&chain.state).unwrap();
    let mut before = Vec::new();
    for i in 0..12 {
        before.push(chain.state.clone());
        let made = chain.next((i == 1).then_some(25), None);
        save(&store, &made, &chain.state);
    }
    let first_hash = before[1].last_block_id.hash.clone();
    assert!(store.prune(13, &chain.state).is_err());
    store.prune(10, &chain.state).unwrap();

    assert_eq!((store.base().unwrap(), store.height().unwrap()), (10, 12));
    assert_eq!(store.height_of(&first_hash).unwrap(), None);
    // Evidence from height 8 is four blocks old and still valid.
    for height in 1..=12 {
        assert_eq!(
            store.block(height).unwrap().is_some(),
            height >= 10,
            "{height}"
        );
        assert_eq!(
            store.results(height).unwrap().is_some(),
            height >= 10,
            "{height}"
        );
        assert_eq!(
            store.meta(height).unwrap().is_some(),
            height >= 8,
            "{height}"
        );
        if height < 12 {
            assert_eq!(
                store.commit(height).unwrap().is_some(),
                height >= 8,
                "{height}"
            );
        }
        if height >= 8 {
            let expected = &before[height as usize - 1];
            assert_eq!(
                store.validators(height).unwrap().unwrap(),
                expected.validators
            );
            assert_eq!(
                store.consensus_params(height).unwrap().unwrap(),
                expected.consensus_params
            );
        }
    }
}

#[test]
fn starts_from_a_snapshot() {
    let dir = tempfile::tempdir().unwrap();
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let mut chain = Chain::new(1);
    let mut made = chain.next(None, None);
    for _ in 0..4 {
        made = chain.next(Some(25), None);
    }
    store.bootstrap(&chain.state).unwrap();
    store.save_seen_commit(&made.seen.to_commit()).unwrap();

    assert_eq!(store.height().unwrap(), 0);
    assert_eq!(store.state().unwrap().unwrap(), chain.state);
    assert!(store.validators(4).unwrap().is_none());
    assert_eq!(
        store.validators(5).unwrap().unwrap(),
        chain.state.last_validators
    );
    assert_eq!(
        store.validators(6).unwrap().unwrap(),
        chain.state.validators
    );
    assert_eq!(
        store.validators(7).unwrap().unwrap(),
        chain.state.next_validators
    );

    let next = chain.next(None, None);
    save(&store, &next, &chain.state);
    assert_eq!((store.base().unwrap(), store.height().unwrap()), (6, 6));
    assert_eq!(
        store.validators(8).unwrap().unwrap(),
        chain.state.next_validators
    );
}

#[test]
fn keeps_only_the_last_results_if_told_to() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("bft.redb");
    let results = abci::ResponseFinalizeBlock::default();
    let kept = |store: &Store| {
        let has = |h: &i64| store.results(*h).unwrap().is_some();
        (1..=1_203).filter(has).collect::<Vec<_>>()
    };

    let store = Store::open(&path).unwrap();
    let old = 1..=1_200;
    store
        .write(|txn| {
            old.clone().try_for_each(|h| put(txn, RESULTS, h, &results))
        })
        .unwrap();
    assert_eq!(kept(&store).len(), 1_200);
    drop(store);

    let store = Store::open(&path).unwrap().discard_results();
    store.save_results(1_201, &results).unwrap();
    assert_eq!(kept(&store), (1_001..=1_201).collect::<Vec<_>>());
    store.save_results(1_202, &results).unwrap();
    assert_eq!(kept(&store), [1_202]);
    // Again, as when the node stopped before the state was saved.
    store.save_results(1_202, &results).unwrap();
    assert_eq!(kept(&store), [1_202]);
}

#[test]
fn compacts_the_file_of_a_stopped_node() {
    let dir = tempfile::tempdir().unwrap();
    let path = dir.path().join("bft.redb");
    let size = || std::fs::metadata(&path).unwrap().len();
    let results = abci::ResponseFinalizeBlock {
        app_hash: vec![1; 100_000].into(),
        ..Default::default()
    };

    let store = Store::open(&path).unwrap().discard_results();
    store
        .write(|txn| (1..200).try_for_each(|h| put(txn, RESULTS, h, &results)))
        .unwrap();
    store.save_results(200, &results).unwrap();
    let error = compact_database(&path).unwrap_err().to_string();
    assert!(error.contains("stop the node"), "{error}");
    drop(store);

    let before = size();
    compact_database(&path).unwrap();
    assert!(size() < before / 2, "{} of {before} bytes left", size());
    let store = Store::open(&path).unwrap();
    assert_eq!(store.results(200).unwrap(), Some(results));
}
