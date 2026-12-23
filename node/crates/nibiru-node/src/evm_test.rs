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

#[test]
fn the_evm_does_not_run_with_extra_eips() {
    let mut state = MemStore::default();
    let ctx = BlockCtx::default();
    let run = |state: &MemStore| with_block(state, &ctx, None, 0, |_| ());
    run(&state).unwrap();
    let mut params = Params::default();
    state.set(&params_key(), &params.encode_to_vec()).unwrap();
    run(&state).unwrap();
    params.extra_eips = vec![3855];
    state.set(&params_key(), &params.encode_to_vec()).unwrap();
    let error = run(&state).unwrap_err().to_string();
    assert!(error.contains("extra_eips [3855]"), "{error}");
}
