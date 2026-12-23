use nibiru_std::cw::testing::{mock_env, MockStorage};
use nibiru_std::cw::{Decimal256, Timestamp};
use serde::Deserialize;

use super::*;

#[cw_serde]
enum Op {
    MaxValidators(u32),
    Jail(Binary),
    Unjail(Binary),
    SetStake {
        operator: Binary,
        consensus_pubkey: Binary,
        tokens: Uint128,
    },
    Unbond {
        delegator: Binary,
        validator: Binary,
        balance: Uint128,
    },
    Redelegate {
        delegator: Binary,
        src: Binary,
        dst: Binary,
        done_ns: u64,
        balance: Uint128,
    },
}

#[derive(Deserialize)]
struct Scenario {
    unbonding_time_ns: u64,
    blocks: Vec<Block>,
    validators: Vec<ValidatorState>,
    unbondings: Vec<Unbonding>,
    redelegations: Vec<Redelegation>,
}

#[derive(Deserialize)]
struct Block {
    height: u64,
    time_ns: u64,
    ops: Vec<Op>,
    updates: Vec<ValidatorUpdate>,
    effects: Vec<Effect>,
    total_power: u64,
}

#[derive(Debug, Deserialize, PartialEq)]
struct ValidatorState {
    operator: Binary,
    status: BondStatus,
    jailed: bool,
    tokens: Uint128,
    last_power: u64,
}

#[derive(Debug, Deserialize, PartialEq)]
struct Entry {
    id: u64,
    balance: Uint128,
}

#[derive(Debug, Deserialize, PartialEq)]
struct Unbonding {
    delegator: Binary,
    validator: Binary,
    entries: Vec<Entry>,
}

#[derive(Debug, Deserialize, PartialEq)]
struct Redelegation {
    delegator: Binary,
    src: Binary,
    dst: Binary,
    entries: Vec<Entry>,
}

fn block_at(height: u64, time_ns: u64) -> BlockInfo {
    BlockInfo {
        height,
        time: Timestamp::from_nanos(time_ns),
        ..mock_env().block
    }
}

fn set_stake(
    storage: &mut dyn Storage,
    operator: &[u8],
    pubkey: &Binary,
    tokens: Uint128,
) {
    let mut validator = VALIDATORS
        .may_load(storage, operator)
        .unwrap()
        .unwrap_or_else(|| Validator {
            consensus_pubkey: pubkey.clone(),
            jailed: false,
            status: BondStatus::Unbonded,
            tokens: Uint128::zero(),
            delegator_shares: Decimal256::zero(),
            unbonding_height: 0,
            unbonding_time: Timestamp::from_nanos(0),
        });
    unrank(storage, operator, &validator).unwrap();
    validator.tokens = tokens;
    validator.delegator_shares = Decimal256::from_ratio(tokens, 1u128);
    VALIDATORS.save(storage, operator, &validator).unwrap();
    rank(storage, operator, &validator).unwrap();
}

fn apply(
    storage: &mut dyn Storage,
    block: &BlockInfo,
    params: &mut Params,
    op: Op,
) {
    let done = block.time.plus_nanos(params.unbonding_time_ns);
    match op {
        Op::MaxValidators(max) => params.max_validators = max,
        Op::Jail(operator) => {
            let mut validator = load(storage, &operator).unwrap();
            validator.jailed = true;
            VALIDATORS.save(storage, &operator, &validator).unwrap();
            unrank(storage, &operator, &validator).unwrap();
        }
        Op::Unjail(operator) => {
            let mut validator = load(storage, &operator).unwrap();
            validator.jailed = false;
            VALIDATORS.save(storage, &operator, &validator).unwrap();
            rank(storage, &operator, &validator).unwrap();
        }
        Op::SetStake {
            operator,
            consensus_pubkey,
            tokens,
        } => set_stake(storage, &operator, &consensus_pubkey, tokens),
        Op::Unbond {
            delegator,
            validator,
            balance,
        } => queues::begin_unbonding(
            storage,
            &delegator,
            &validator,
            block.height,
            done,
            balance,
        )
        .unwrap(),
        Op::Redelegate {
            delegator,
            src,
            dst,
            done_ns,
            balance,
        } => queues::begin_redelegation(
            storage,
            &delegator,
            &src,
            &dst,
            block.height,
            Timestamp::from_nanos(done_ns),
            balance,
            Decimal256::one(),
        )
        .unwrap(),
    }
}

fn check_final_state(storage: &dyn Storage, scenario: &Scenario) {
    let last = last_set(storage).unwrap().validators;
    let validators: Vec<_> = VALIDATORS
        .range(storage, None, None, Order::Ascending)
        .map(|item| {
            let (operator, validator) = item.unwrap();
            let operator = Binary::from(operator);
            ValidatorState {
                last_power: last
                    .iter()
                    .find(|last| last.operator == operator)
                    .map_or(0, |last| last.power),
                operator,
                status: validator.status,
                jailed: validator.jailed,
                tokens: validator.tokens,
            }
        })
        .collect();
    // Go sorts by address length first.
    assert_eq!(validators.len(), scenario.validators.len());
    for want in &scenario.validators {
        assert!(validators.contains(want), "missing {want:?}");
    }

    let unbondings: Vec<_> = queues::UNBONDINGS
        .range(storage, None, None, Order::Ascending)
        .map(|item| {
            let ((delegator, validator), entries) = item.unwrap();
            Unbonding {
                delegator: delegator.into(),
                validator: validator.into(),
                entries: entries
                    .into_iter()
                    .map(|entry| Entry {
                        id: entry.id,
                        balance: entry.balance,
                    })
                    .collect(),
            }
        })
        .collect();
    assert_eq!(unbondings.len(), scenario.unbondings.len());
    for want in &scenario.unbondings {
        assert!(unbondings.contains(want), "missing {want:?}");
    }

    let redelegations: Vec<_> = queues::REDELEGATIONS
        .range(storage, None, None, Order::Ascending)
        .map(|item| {
            let ((delegator, src, dst), entries) = item.unwrap();
            Redelegation {
                delegator: delegator.into(),
                src: src.into(),
                dst: dst.into(),
                entries: entries
                    .into_iter()
                    .map(|entry| Entry {
                        id: entry.id,
                        balance: entry.initial_balance,
                    })
                    .collect(),
            }
        })
        .collect();
    assert_eq!(redelegations.len(), scenario.redelegations.len());
    for want in &scenario.redelegations {
        assert!(redelegations.contains(want), "missing {want:?}");
    }
}

/// Replays blocks recorded from the Go staking keeper by
/// `testdata/vectors_test.go`.
#[test]
fn matches_the_go_keeper() {
    let vectors = include_str!("../testdata/end_block.json");
    for (index, line) in vectors.lines().enumerate() {
        let mut scenario: Scenario = serde_json::from_str(line).unwrap();
        let mut storage = MockStorage::new();
        let mut params = Params {
            unbonding_time_ns: scenario.unbonding_time_ns,
            max_validators: 0,
            max_entries: 7,
        };
        for expected in std::mem::take(&mut scenario.blocks) {
            let at = format!("scenario {index} height {}", expected.height);
            let block = block_at(expected.height, expected.time_ns);
            for op in expected.ops {
                apply(&mut storage, &block, &mut params, op);
            }
            let got = end_block(&mut storage, &block, &params).unwrap();
            assert_eq!(got.updates, expected.updates, "{at}");
            assert_eq!(got.effects, expected.effects, "{at}");
            assert_eq!(
                last_set(&storage).unwrap().total_power,
                expected.total_power,
                "{at}"
            );
        }
        check_final_state(&storage, &scenario);
    }
}

const PARAMS: Params = Params {
    unbonding_time_ns: 1_000,
    max_validators: 3,
    max_entries: 7,
};

/// A block without stake changes must not cost more as validators are added.
#[test]
fn quiet_block_reads_no_validators_and_writes_nothing() {
    let mut storage = MockStorage::new();
    for id in 1..=5u8 {
        let tokens = Uint128::new(id as u128 * POWER_REDUCTION);
        set_stake(&mut storage, &[id; 20], &[id; 32].into(), tokens);
    }
    let first = end_block(&mut storage, &block_at(1, 1), &PARAMS).unwrap();
    assert_eq!(first.updates.len(), 3);

    VALIDATORS.clear(&mut storage);
    let dump = |storage: &MockStorage| {
        storage
            .range(None, None, Order::Ascending)
            .collect::<Vec<_>>()
    };
    let before = dump(&storage);
    let quiet = end_block(&mut storage, &block_at(2, 2), &PARAMS).unwrap();
    assert_eq!(quiet, EndBlock::default());
    assert_eq!(dump(&storage), before);
}

#[test]
fn a_burst_of_mature_unbondings_is_paid_in_order_over_several_blocks() {
    let mut storage = MockStorage::new();
    let done = Timestamp::from_nanos(10);
    for id in 0..250u32 {
        queues::begin_unbonding(
            &mut storage,
            &id.to_be_bytes(),
            b"validator",
            1,
            done,
            Uint128::new(5),
        )
        .unwrap();
    }

    let early = end_block(&mut storage, &block_at(2, 9), &PARAMS).unwrap();
    assert_eq!(early, EndBlock::default());

    let mut paid = Vec::new();
    for (height, count) in [(3, 100), (4, 100), (5, 50), (6, 0)] {
        let block = block_at(height, 10 + height);
        let effects = end_block(&mut storage, &block, &PARAMS).unwrap().effects;
        let before = paid.len();
        paid.extend(effects.into_iter().filter_map(|effect| match effect {
            Effect::PayUnbonding { delegator, amount } => {
                assert_eq!(amount, Uint128::new(5));
                Some(delegator)
            }
            _ => None,
        }));
        assert_eq!(paid.len() - before, count);
    }
    let want: Vec<Binary> =
        (0..250u32).map(|id| id.to_be_bytes().into()).collect();
    assert_eq!(paid, want);
    assert!(queues::UNBONDINGS.is_empty(&storage));
    assert!(queues::UNBONDINGS_BY_VALIDATOR.is_empty(&storage));
}

#[test]
fn a_ranking_that_disagrees_with_the_record_is_an_error() {
    let mut storage = MockStorage::new();
    let operator = [1u8; 20];
    let tokens = Uint128::new(POWER_REDUCTION);
    set_stake(&mut storage, &operator, &[1; 32].into(), tokens);
    let mut validator = load(&storage, &operator).unwrap();
    validator.tokens += tokens;
    VALIDATORS.save(&mut storage, &operator, &validator).unwrap();
    end_block(&mut storage, &block_at(1, 1), &PARAMS).unwrap_err();
}
