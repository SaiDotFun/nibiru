use std::path::Path;
use std::sync::atomic::Ordering::SeqCst;

use crate::testnode::{FailAt, Node};
use crate::{Genesis, Store};
use nibiru_bft_types::proto::abci::{ResponseFinalizeBlock, ValidatorUpdate};
use nibiru_bft_types::{Bytes, State};

/// The state after `blocks` blocks without any failure.
fn undisturbed(blocks: usize) -> State {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(blocks);
    node.chain.state
}

/// Each application run must have reached the undisturbed state, and the node
/// must be able to go on from it.
fn recovers(name: &str, disturb: impl FnOnce(&mut Node, &Path)) {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    disturb(&mut node, dir.path());
    let mut node = node.restart(dir.path());
    let height = node.chain.state.last_block_height;
    assert_eq!(height, node.store.height().unwrap(), "{name}");
    assert_eq!(
        node.store.state().unwrap().unwrap(),
        node.chain.state,
        "{name}"
    );
    node.run(2);
    assert_eq!(node.chain.state, undisturbed(height as usize + 2), "{name}");
}

#[test]
fn a_new_chain_starts_and_restarts() {
    recovers("before the first block", |_, _| {});
    recovers("after three blocks", |node, _| node.run(3));
}

/// Stops the node after each step of applying block 1 and block 4.
#[test]
fn recovers_from_a_stop_at_each_step() {
    for done in [0, 3] {
        recovers("block saved", |node, _| {
            node.run(done);
            node.decide();
        });
        for at in [FailAt::Finalize, FailAt::BeforeCommit, FailAt::AfterCommit] {
            recovers(&format!("{at:?} after {done}"), |node, _| {
                node.run(done);
                let (block, id) = node.decide();
                *node.app.fail_at.lock().unwrap() = Some(at);
                node.executor
                    .apply(&node.chain.state, id, block)
                    .unwrap_err();
            });
        }
    }
}

#[test]
fn replays_blocks_that_the_application_lost() {
    for left in 0..=4 {
        recovers(&format!("left with {left} blocks"), |node, _| {
            node.run(4);
            node.app.roll_back(left);
        });
        // The state is one block behind the store too.
        recovers(
            &format!("left with {left} blocks, one unapplied"),
            |node, _| {
                node.run(4);
                node.decide();
                node.app.roll_back(left);
            },
        );
    }
}

#[test]
fn refuses_an_application_with_another_history() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(3);
    let genesis = Genesis {
        state: node.chain.state.clone(),
        app_state: Bytes::new(),
    };
    let handshake =
        |node: &Node| crate::handshake(&*node.app, &node.store, &genesis);
    handshake(&node).unwrap();

    let last = node.app.committed.lock().unwrap().pop().unwrap();
    node.app.committed.lock().unwrap().push((3, "other".into()));
    assert!(handshake(&node).is_err(), "wrong hash at the same height");
    node.app.committed.lock().unwrap().pop();
    node.app.committed.lock().unwrap().push((2, "other".into()));
    assert!(handshake(&node).is_err(), "wrong hash one block behind");
    node.app.committed.lock().unwrap().push((4, last.1));
    assert!(handshake(&node).is_err(), "ahead of the block store");
}

/// The application lost blocks 3 and 4, and runs them again.
#[test]
fn a_block_that_runs_again_must_have_the_same_results() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(4);
    let genesis = Genesis {
        state: node.chain.state.clone(),
        app_state: Bytes::new(),
    };
    let handshake = |change: fn(&mut ResponseFinalizeBlock)| {
        node.app.roll_back(2);
        let saved = node.store.results(3).unwrap().unwrap();
        let mut results = saved.clone();
        change(&mut results);
        node.store.save_results(3, &results).unwrap();
        let state = crate::handshake(&*node.app, &node.store, &genesis);
        node.store.save_results(3, &saved).unwrap();
        let height = node.app.committed.lock().unwrap().last().unwrap().0;
        (state.is_ok(), height)
    };
    let changes: [fn(&mut ResponseFinalizeBlock); 3] = [
        |r| r.app_hash = "other".into(),
        |r| r.tx_results[0].gas_used += 1,
        |r| r.validator_updates.push(ValidatorUpdate::default()),
    ];
    for change in changes {
        assert_eq!(handshake(change), (false, 2), "block 3 is not committed");
    }
    // A log is not part of what nodes agree on.
    let log = |r: &mut ResponseFinalizeBlock| r.tx_results[0].log = "a".into();
    assert_eq!(handshake(log), (true, 4));
}

/// The store kept only the results of the last block, so the headers have to
/// show that an earlier one ran differently.
#[test]
fn compares_with_the_headers_if_the_results_are_gone() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(4);
    let genesis = Genesis {
        state: node.chain.state.clone(),
        app_state: Bytes::new(),
    };
    let app = node.app.clone();
    drop(node);
    let store = Store::open(&dir.path().join("bft.redb")).unwrap();
    let store = store.discard_results();
    let last = store.results(4).unwrap().unwrap();
    store.save_results(4, &last).unwrap();
    assert!(store.results(2).unwrap().is_none());

    let handshake = |extra_gas| {
        app.roll_back(1);
        app.extra_gas.store(extra_gas, SeqCst);
        let state = crate::handshake(&*app, &store, &genesis);
        let height = app.committed.lock().unwrap().last().unwrap().0;
        (state.is_ok(), height)
    };
    assert_eq!(handshake(1), (false, 2), "block 3 does not run");
    assert_eq!(handshake(0), (true, 4));
}
