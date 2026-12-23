//! Ports of the share and commission tests in Go's x/staking/types.
use super::*;

fn dec(text: &str) -> LegacyDec {
    text.parse().unwrap()
}

fn rates(rate: &str, max: &str, change: &str) -> CommissionRates {
    CommissionRates {
        rate: dec(rate),
        max_rate: dec(max),
        max_change_rate: dec(change),
    }
}

fn validator(tokens: u128, shares: &str) -> Validator {
    let commission = Commission {
        commission_rates: rates("0.4", "0.8", "0.1"),
        update_time: Timestamp::from_seconds(1_000_000),
    };
    let mut validator = Validator::new(
        ValAddr(vec![1; 20]),
        [7; 32],
        Description::default(),
        commission,
        Uint128::one(),
    );
    validator.tokens = tokens.into();
    validator.delegator_shares = dec(shares);
    validator
}

#[test]
fn share_tokens() {
    let mut v = validator(100, "100");
    assert_eq!(v.tokens_from_shares(dec("50")).unwrap(), dec("50"));
    v.tokens = 50u128.into();
    assert_eq!(v.tokens_from_shares(dec("50")).unwrap(), dec("25"));
    assert_eq!(v.tokens_from_shares(dec("10")).unwrap(), dec("5"));
}

#[test]
fn add_tokens() {
    let mut v = validator(0, "0");
    for (amount, total) in [(6u128, 6u128), (3, 9)] {
        assert_eq!(
            v.add_tokens(amount.into()).unwrap(),
            dec(&amount.to_string())
        );
        assert_eq!(v.delegator_shares, dec(&total.to_string()));
        assert_eq!(v.tokens.u128(), total);
    }

    // Slashed to zero with shares left: no exchange rate.
    let mut v = validator(0, "9");
    assert!(v.invalid_ex_rate());
    assert_eq!(
        v.add_tokens(1u128.into()).unwrap_err(),
        ContractError::InsufficientShares
    );
}

#[test]
fn remove_shares() {
    let mut v = validator(100, "100");
    assert_eq!(v.remove_shares(dec("10")).unwrap().u128(), 10);
    assert_eq!((v.tokens.u128(), v.delegator_shares), (90, dec("90")));

    // From Go's random tests: 29 * 5102 / 115 truncates to 1286.
    let mut v = validator(5102, "115");
    assert_eq!(v.remove_shares(dec("29")).unwrap().u128(), 1286);

    // The last share takes the remainder.
    let remaining = v.delegator_shares;
    assert_eq!(v.remove_shares(remaining).unwrap().u128(), 5102 - 1286);
    assert!(v.tokens.is_zero() && v.delegator_shares.is_zero());
}

#[test]
fn possible_overflow() {
    let shares = dec("391432570689183511").quo(dec("40113011844664")).unwrap();
    let mut v = validator(2159, &shares.to_string());
    let issued = v.add_tokens(71u128.into()).unwrap();
    assert!(issued.is_positive());
    assert_eq!(v.tokens.u128(), 2230);
}

#[test]
fn commission_validate() {
    use ContractError::*;
    for (input, expected) in [
        (rates("0", "-1", "0"), Some(CommissionNegative)),
        (rates("0", "2", "0"), Some(CommissionHuge)),
        (rates("-1", "0", "0"), Some(CommissionNegative)),
        (rates("0.75", "0.5", "0"), Some(CommissionGtMaxRate)),
        (rates("1", "1", "-1"), Some(CommissionChangeRateNegative)),
        (rates("0.5", "0.75", "0.9"), Some(CommissionChangeRateGtMaxRate)),
        (rates("0.2", "1", "0.1"), None),
        (rates("0", "0", "0"), None),
    ] {
        assert_eq!(input.validate().err(), expected, "{input:?}");
    }
}

#[test]
fn commission_validate_new_rate() {
    use ContractError::*;
    let commission = validator(0, "0").commission;
    let day = 24 * 3600;
    for (rate, seconds, expected) in [
        ("0.5", 0, Some(CommissionUpdateTime)),
        ("0.5", day - 1, Some(CommissionUpdateTime)),
        ("0.5", day, None),
        ("-1", 2 * day, Some(CommissionNegative)),
        ("0.9", 2 * day, Some(CommissionGtMaxRate)),
        ("0.6", 2 * day, Some(CommissionGtMaxChangeRate)),
        ("0.1", 2 * day, None),
    ] {
        let now = commission.update_time.plus_seconds(seconds);
        let result = commission.validate_new_rate(dec(rate), now);
        assert_eq!(result.err(), expected, "{rate} after {seconds}s");
    }
}

#[test]
fn unbondings_of_one_block_share_an_entry() {
    let entry = |height, id| UnbondingEntry {
        creation_height: height,
        completion_time: Timestamp::from_seconds(9),
        initial_balance: 5u128.into(),
        balance: 5u128.into(),
        unbonding_id: id,
    };
    let mut ubd = UnbondingDelegation {
        delegator: AccAddr(vec![1; 20]),
        validator: ValAddr(vec![2; 20]),
        entries: vec![],
    };
    for (height, id) in [(1, 1), (1, 2), (2, 3)] {
        ubd.add_entry(entry(height, id)).unwrap();
    }
    assert_eq!(ubd.entries.len(), 2);
    assert_eq!(ubd.entries[0].balance.u128(), 10);
    assert_eq!(ubd.entries[0].initial_balance.u128(), 10);
    assert_eq!(ubd.entries[0].unbonding_id, 1);
}
