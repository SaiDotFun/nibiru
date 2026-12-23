use nibiru_node_types::MemStore;

use super::*;

#[test]
fn new_limits_start_after_the_upgrade_block() {
    let mut state = MemStore::default();
    let at = |height| BlockCtx {
        height,
        ..Default::default()
    };
    assert!(!new_limits_apply(&state, &at(9)).unwrap());
    let key = store_key("upgrade", b"messageValidationUpgradeHeight");
    state.set(&key, &7u64.to_be_bytes()).unwrap();
    assert!(!new_limits_apply(&state, &at(7)).unwrap());
    assert!(new_limits_apply(&state, &at(8)).unwrap());
}

#[test]
fn a_rejected_transaction_does_not_move_the_block() {
    let moved = |tx_index, text: &str| BlockProgress {
        tx_index,
        last_error: Some(text.into()),
        ..Default::default()
    };
    let mut block = EvmBlock {
        next: Some(moved(1, "a")),
        ..Default::default()
    };
    block.finish(false);
    assert_eq!(block.progress.tx_index, 0);
    assert_eq!(block.progress.last_error.as_deref(), Some("a"));
    block.next = Some(moved(1, "b"));
    block.finish(true);
    block.finish(true);
    assert_eq!(block.progress.tx_index, 1);
}
