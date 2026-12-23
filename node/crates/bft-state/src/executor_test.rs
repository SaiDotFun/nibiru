use nibiru_bft_types::BlockIdFlag;

use crate::testnode::Node;

#[test]
fn holds_the_pool_from_finalize_to_update() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(1);
    let log = node.app.log.lock().unwrap().clone();
    assert_eq!(log, ["lock", "finalize", "commit", "update", "unlock"]);
}

#[test]
fn tells_the_application_who_signed() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    node.run(2);
    let requests = node.app.finalized.lock().unwrap();
    assert!(requests[0]
        .decided_last_commit
        .as_ref()
        .unwrap()
        .votes
        .is_empty());
    let votes = &requests[1].decided_last_commit.as_ref().unwrap().votes;
    assert_eq!(votes.len(), 4);
    for (vote, val) in votes
        .iter()
        .zip(node.chain.state.last_validators.validators())
    {
        let sent = vote.validator.as_ref().unwrap();
        assert_eq!(
            (&sent.address, sent.power),
            (&val.address, val.voting_power)
        );
        assert_eq!(vote.block_id_flag, BlockIdFlag::Commit as i32);
    }
}

/// Subscribers get each block after its state is on disk.
#[test]
fn publishes_committed_blocks() {
    let dir = tempfile::tempdir().unwrap();
    let mut node = Node::new(dir.path());
    let mut blocks = node.executor.subscribe();
    node.run(2);
    for height in 1..=2 {
        let sent = blocks.try_recv().unwrap();
        assert_eq!(sent.block.header.height, height);
        assert_eq!(sent.id.hash, sent.block.hash());
        assert_eq!(node.store.results(height).unwrap().unwrap(), *sent.results);
    }
    assert!(blocks.try_recv().is_err());
}
