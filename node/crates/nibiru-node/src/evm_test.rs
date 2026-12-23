use nibiru_node_types::MemStore;
use nibiru_node_wasm_host::keys;

use nibiru_node_wasm_host::keys;

use super::*;
use crate::modules::sudo_key;

/// Registers a contract for `role` and returns its store.
fn contract(state: &mut MemStore, role: &str) -> Vec<u8> {
    state.set(&keys::x_contract(role), &[7; 32]).unwrap();
    keys::contract_store(&[7; 32])
}

#[test]
fn a_validator_in_the_staking_contract_is_the_coinbase() {
    let mut state = MemStore::default();
    let store = contract(&mut state, "x/staking");
    let (consensus, operator) = ([1; 20], [2; 20]);
    let key =
        |prefix, address: &[u8]| [&store[..], &[prefix, 20], address].concat();
    state.set(&key(0x22, &consensus), &operator).unwrap();
    state.set(&key(0x21, &operator), b"validator").unwrap();
    let ctx = BlockCtx {
        height: 5,
        proposer: consensus.to_vec(),
        ..Default::default()
    };
    assert_eq!(coinbase(&state, &ctx).unwrap(), Address::from(operator));
}

#[test]
fn actors_of_the_sudo_contract_pay_nothing() {
    let mut state = MemStore::default();
    let to = Address::from([3; 20]);
    let native = ZeroGasActors {
        always_zero_gas_contracts: vec![Address::from([4; 20]).to_string()],
        ..Default::default()
    };
    state.set(&sudo_key(2), &native.encode_to_vec()).unwrap();
    assert!(!is_zero_gas(&state, Some(to)).unwrap());

    let store = contract(&mut state, "x/sudo");
    let item = [&store[..], b"zero_gas_actors"].concat();
    let json = format!(
        r#"{{"senders":[],"contracts":[],"always_zero_gas_contracts":["{to}"]}}"#
    );
    state.set(&item, json.as_bytes()).unwrap();
    assert!(is_zero_gas(&state, Some(to)).unwrap());
    // The module's old record no longer counts.
    assert!(!is_zero_gas(&state, Some([4; 20].into())).unwrap());

    state.set(&item, b"{").unwrap();
    assert_eq!(zero_gas_actors(&state).unwrap(), Default::default());
}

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
    let dir = tempfile::tempdir().unwrap();
    let host = crate::steps::tests::modules(dir.path()).wasm;
    let run = |state: &MemStore| with_block(&host, state, &ctx, None, 0, |_| ());
    run(&state).unwrap();
    let mut params = Params::default();
    state.set(&params_key(), &params.encode_to_vec()).unwrap();
    run(&state).unwrap();
    params.extra_eips = vec![3855];
    state.set(&params_key(), &params.encode_to_vec()).unwrap();
    let error = run(&state).unwrap_err().to_string();
    assert!(error.contains("extra_eips [3855]"), "{error}");
}
