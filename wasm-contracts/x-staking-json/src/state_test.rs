use nibiru_std::cw::testing::MockStorage;

use super::*;

/// Ties in power decide who gets the last seat, so the scan must keep the Go
/// module's order: longer addresses first, then the lowest address.
#[test]
fn equal_power_keeps_the_go_order() {
    let mut storage = MockStorage::new();
    let short_low = vec![1; 20];
    let short_high = vec![2; 20];
    let long = vec![9; 32];
    for operator in [&short_high, &long, &short_low] {
        let key = (
            7,
            operator.len() as u8,
            operator.iter().map(|b| !b).collect(),
        );
        BY_POWER.save(&mut storage, key, &Empty {}).unwrap();
    }
    BY_POWER
        .save(&mut storage, (0, 20, vec![0; 20]), &Empty {})
        .unwrap();
    let order: Vec<_> = strongest(&storage, 10).unwrap();
    assert_eq!(
        order,
        [long, short_low, short_high].map(|operator| (ValAddr(operator), 7))
    );
    assert_eq!(strongest(&storage, 1).unwrap().len(), 1);
}

#[test]
fn slashing_visits_shorter_delegators_first() {
    let mut storage = MockStorage::new();
    let validator = ValAddr(vec![3; 20]);
    let (long, short) = (AccAddr(vec![1; 32]), AccAddr(vec![2; 20]));
    for delegator in [&long, &short] {
        let ubd = UnbondingDelegation {
            delegator: delegator.clone(),
            validator: validator.clone(),
            entries: vec![UnbondingEntry {
                creation_height: 1,
                completion_time: Timestamp::from_nanos(u64::MAX),
                initial_balance: Uint128::new(5),
                balance: Uint128::MAX,
                unbonding_id: u64::MAX,
            }],
        };
        save_unbonding_delegation(&mut storage, &ubd);
        assert_eq!(
            unbonding_delegation(&storage, delegator, &validator).unwrap(),
            Some(ubd)
        );
    }
    let order: Vec<_> = unbonding_delegations_from(&storage, &validator)
        .unwrap()
        .into_iter()
        .map(|ubd| ubd.delegator)
        .collect();
    assert_eq!(order, [short, long]);
}

/// Go's JSON encoder escapes some characters that this crate writes as they
/// are, and activation writes records with Go's encoder.
#[test]
fn reads_the_escapes_that_go_writes() {
    let mut storage = MockStorage::new();
    let key = VALIDATORS.key(&[4; 20]);
    let operator = ValAddr(vec![4; 20]);
    let json = format!(
        r#"{{"operator":"{operator}","consensus_pubkey":{:?},"jailed":false,
        "status":"bonded","tokens":"1","delegator_shares":"1.000000000000000000",
        "description":{{"moniker":"\u2028\u2029\u001f\"\\\n\ufffd<&>é","identity":"",
        "website":"","security_contact":"","details":""}},"unbonding_height":0,
        "unbonding_time":"0","commission":{{"commission_rates":{{"rate":"0.0",
        "max_rate":"0.0","max_change_rate":"0.0"}},"update_time":"0"}},
        "min_self_delegation":"1","unbonding_ids":[18446744073709551615]}}"#,
        [7u8; 32]
    );
    storage.set(&key, json.as_bytes());
    let validator = must_validator(&storage, &operator).unwrap();
    assert_eq!(
        validator.description.moniker,
        "\u{2028}\u{2029}\u{1f}\"\\\n\u{fffd}<&>é"
    );
    assert_eq!(validator.unbonding_ids, [u64::MAX]);
}
