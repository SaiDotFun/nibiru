use std::cell::Cell;
use std::rc::Rc;

use nibiru_std::cw::testing::{
    mock_env, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    Binary, CosmosMsg, DepsMut, QuerierWrapper, Timestamp, Uint64,
};
use nibiru_std::cw_schema::cw_serde;
use serde::Deserialize;
use sha2::{Digest, Sha256};

use super::*;
use nibiru_std::legacy_dec::LegacyDec;
use nibiru_std::xcontract::HostQuery;
use crate::contract::sudo;
use crate::msg::{Effect, SudoMsg};
use crate::types::{
    AccAddr, Commission, CommissionRates, Description, Params, Redelegation,
    RedelegationEntry, UnbondingDelegation, UnbondingEntry, POWER_REDUCTION,
};

#[cw_serde]
enum Op {
    MaxValidators(u32),
    Jail(ValAddr),
    Unjail(ValAddr),
    SetStake {
        operator: ValAddr,
        consensus_pubkey: Binary,
        tokens: Uint128,
    },
    Unbond {
        delegator: AccAddr,
        validator: ValAddr,
        balance: Uint128,
    },
    Redelegate {
        delegator: AccAddr,
        src: ValAddr,
        dst: ValAddr,
        done_ns: u64,
        balance: Uint128,
    },
}

#[derive(Deserialize)]
struct Scenario {
    unbonding_time_ns: u64,
    blocks: Vec<Block>,
}

#[derive(Deserialize)]
struct Block {
    height: i64,
    time_ns: u64,
    ops: Vec<Op>,
    updates: Binary,
    effects: Vec<Effect>,
    store: Binary,
}

fn params(unbonding_time_ns: u64, max_validators: u32) -> Params {
    Params {
        unbonding_time: Uint64::new(unbonding_time_ns),
        max_validators,
        max_entries: 7,
        historical_entries: 10_000,
        bond_denom: "stake".to_string(),
        min_commission_rate: LegacyDec::ZERO,
    }
}

fn ctx(storage: &mut dyn Storage, height: i64, time_ns: u64) -> Ctx<'_> {
    Ctx {
        storage,
        height,
        time: Timestamp::from_nanos(time_ns),
        bond_denom: "stake".to_string(),
        effects: vec![],
    }
}

fn set_stake(
    storage: &mut dyn Storage,
    operator: ValAddr,
    pubkey: [u8; 32],
    tokens: Uint128,
) {
    let mut validator =
        state::validator(storage, &operator)
            .unwrap()
            .unwrap_or_else(|| {
                Validator::new(
                    operator,
                    pubkey,
                    Description {
                        moniker: "validator".to_string(),
                        ..Default::default()
                    },
                    Commission {
                        commission_rates: CommissionRates {
                            rate: LegacyDec::ZERO,
                            max_rate: LegacyDec::ZERO,
                            max_change_rate: LegacyDec::ZERO,
                        },
                        update_time: Timestamp::from_nanos(0),
                    },
                    Uint128::one(),
                )
            });
    state::remove_power_index(storage, &validator).unwrap();
    validator.tokens = tokens;
    validator.delegator_shares = LegacyDec::from_int(tokens);
    state::set_validator(storage, &validator);
    state::set_cons_addr_index(storage, &validator);
    state::set_power_index(storage, &validator).unwrap();
}

fn unbond(
    ctx: &mut Ctx,
    delegator: AccAddr,
    validator: ValAddr,
    done: Timestamp,
    balance: Uint128,
) {
    let entry = UnbondingEntry {
        creation_height: ctx.height,
        completion_time: done,
        initial_balance: balance,
        balance,
        unbonding_id: state::next_unbonding_id(ctx.storage).unwrap(),
    };
    let mut ubd =
        state::unbonding_delegation(ctx.storage, &delegator, &validator)
            .unwrap()
            .unwrap_or(UnbondingDelegation {
                delegator,
                validator,
                entries: vec![],
            });
    ubd.add_entry(entry).unwrap();
    state::save_unbonding_delegation(ctx.storage, &ubd);
    state::queue_unbonding(ctx.storage, &ubd, done).unwrap();
}

fn redelegate(
    ctx: &mut Ctx,
    delegator: AccAddr,
    validator_src: ValAddr,
    validator_dst: ValAddr,
    done: Timestamp,
    balance: Uint128,
) {
    let entry = RedelegationEntry {
        creation_height: ctx.height,
        completion_time: done,
        initial_balance: balance,
        shares_dst: LegacyDec::ONE,
        unbonding_id: state::next_unbonding_id(ctx.storage).unwrap(),
    };
    let mut red = state::redelegation(
        ctx.storage,
        &delegator,
        &validator_src,
        &validator_dst,
    )
    .unwrap()
    .unwrap_or(Redelegation {
        delegator,
        validator_src,
        validator_dst,
        entries: vec![],
    });
    red.entries.push(entry);
    state::save_redelegation(ctx.storage, &red);
    state::queue_redelegation(ctx.storage, &red, done).unwrap();
}

fn set_jailed(storage: &mut dyn Storage, operator: &ValAddr, jailed: bool) {
    let mut validator = state::must_validator(storage, operator).unwrap();
    validator.jailed = jailed;
    state::set_validator(storage, &validator);
    if jailed {
        state::remove_power_index(storage, &validator).unwrap();
    } else {
        state::set_power_index(storage, &validator).unwrap();
    }
}

fn apply(ctx: &mut Ctx, unbonding_time_ns: u64, op: Op) {
    match op {
        Op::MaxValidators(max) => {
            state::set_params(ctx.storage, &params(unbonding_time_ns, max))
        }
        Op::Jail(operator) => set_jailed(ctx.storage, &operator, true),
        Op::Unjail(operator) => set_jailed(ctx.storage, &operator, false),
        Op::SetStake {
            operator,
            consensus_pubkey,
            tokens,
        } => set_stake(
            ctx.storage,
            operator,
            consensus_pubkey.as_slice().try_into().unwrap(),
            tokens,
        ),
        Op::Unbond {
            delegator,
            validator,
            balance,
        } => {
            let done = ctx.time.plus_nanos(unbonding_time_ns);
            unbond(ctx, delegator, validator, done, balance)
        }
        Op::Redelegate {
            delegator,
            src,
            dst,
            done_ns,
            balance,
        } => {
            let done = Timestamp::from_nanos(done_ns);
            redelegate(ctx, delegator, src, dst, done, balance)
        }
    }
}

fn store_hash(storage: &dyn Storage) -> Binary {
    let mut hash = Sha256::new();
    for (key, value) in storage.range(None, None, Order::Ascending) {
        for part in [key, value] {
            hash.update((part.len() as u32).to_be_bytes());
            hash.update(part);
        }
    }
    Binary::from(hash.finalize().as_slice())
}

/// Replays blocks recorded from the Go staking keeper by
/// `testdata/vectors_test.go`, and compares the updates, the effects and every
/// byte of storage.
#[test]
fn matches_the_go_keeper() {
    let vectors = include_str!("../testdata/end_block.json");
    for (index, line) in vectors.lines().enumerate() {
        let scenario: Scenario = serde_json::from_str(line).unwrap();
        let mut storage = MockStorage::new();
        for block in scenario.blocks {
            let at = format!("scenario {index} height {}", block.height);
            let mut ctx = ctx(&mut storage, block.height, block.time_ns);
            for op in block.ops {
                apply(&mut ctx, scenario.unbonding_time_ns, op);
            }
            let (updates, effects) =
                sudo_end_block(&mut storage, block.height, block.time_ns);
            assert_eq!(
                ValidatorUpdates::decode(updates.as_slice()).unwrap(),
                ValidatorUpdates::decode(block.updates.as_slice()).unwrap(),
                "{at}"
            );
            assert_eq!(updates, block.updates, "{at}");
            assert_eq!(effects, block.effects, "{at}");
            assert_eq!(store_hash(&storage), block.store, "{at}");
        }
    }
}

/// Ends a block the way the host does, and returns the bytes and the effects
/// that reach it.
fn sudo_end_block(
    storage: &mut MockStorage,
    height: i64,
    time_ns: u64,
) -> (Binary, Vec<Effect>) {
    let mut env = mock_env();
    env.block.height = height as u64;
    env.block.time = Timestamp::from_nanos(time_ns);
    let querier = MockQuerier::<HostQuery>::new(&[]);
    let deps = DepsMut {
        storage,
        api: &MockApi::default(),
        querier: QuerierWrapper::new(&querier),
    };
    let response = sudo(deps, env, SudoMsg::EndBlock {}).unwrap();
    let mut effects = vec![];
    for message in response.messages {
        match message.msg {
            CosmosMsg::Custom(host) => effects.extend(host.staking),
            other => panic!("unexpected message {other:?}"),
        }
    }
    (response.data.unwrap(), effects)
}

/// Validators 1 to 5 with as many units of power, and room for three.
fn five_validators() -> MockStorage {
    let mut storage = MockStorage::new();
    state::set_params(&mut storage, &params(1_000, 3));
    for id in 1..=5u8 {
        let tokens = Uint128::new(id as u128 * POWER_REDUCTION);
        set_stake(&mut storage, ValAddr(vec![id; 20]), [id; 32], tokens);
    }
    storage
}

/// A block without stake changes must not cost more as validators are added.
#[test]
fn quiet_block_reads_no_validators_and_writes_nothing() {
    let mut storage = five_validators();
    let updates = end_block(&mut ctx(&mut storage, 1, 1)).unwrap().updates;
    assert_eq!(updates.len(), 3);

    for id in 1..=5u8 {
        storage.remove(&key::of(key::VALIDATOR, &[&[id; 20]]));
    }
    let before = store_hash(&storage);
    let mut ctx = ctx(&mut storage, 2, 2);
    assert!(end_block(&mut ctx).unwrap().updates.is_empty());
    assert!(ctx.effects.is_empty());
    assert_eq!(store_hash(&storage), before);
}

/// The amounts paid and the order of delegators, with any block's payments
/// limited.
#[test]
fn a_burst_of_mature_entries_finishes_in_order_over_several_blocks() {
    let mut storage = five_validators();
    end_block(&mut ctx(&mut storage, 1, 1)).unwrap();
    let delegator = |id: u32| AccAddr(id.to_be_bytes().repeat(5));
    let (src, dst) = (ValAddr(vec![4; 20]), ValAddr(vec![5; 20]));
    let empty = store_len(&storage);
    let mut begin = ctx(&mut storage, 2, 2);
    for id in 0..250u32 {
        // Two lists, so that one block's limit falls inside the second.
        let done = Timestamp::from_nanos(if id < 70 { 10 } else { 11 });
        let amount = Uint128::new(5);
        unbond(&mut begin, delegator(id), src.clone(), done, amount);
        redelegate(
            &mut begin,
            delegator(id),
            src.clone(),
            dst.clone(),
            done,
            amount,
        );
    }

    let mut early = ctx(&mut storage, 3, 9);
    end_block(&mut early).unwrap();
    assert!(early.effects.is_empty());

    let mut paid = vec![];
    let mut redelegated: Vec<AccAddr> = vec![];
    for (height, count) in [(4, 100), (5, 100), (6, 50), (7, 0)] {
        let mut ctx = ctx(&mut storage, height, 20);
        end_block(&mut ctx).unwrap();
        let before = (paid.len(), redelegated.len());
        for effect in ctx.effects {
            match effect {
                Effect::UndelegateCoins { delegator, amount } => {
                    assert_eq!(amount.amount, Uint128::new(5));
                    paid.push(delegator);
                }
                Effect::Event { kind, attributes }
                    if kind == "complete_redelegation" =>
                {
                    redelegated.push(attributes[1].1.parse().unwrap());
                }
                _ => {}
            }
        }
        assert_eq!(paid.len() - before.0, count);
        assert_eq!(redelegated.len() - before.1, count);
    }
    let want: Vec<_> = (0..250).map(delegator).collect();
    assert_eq!(paid, want);
    assert_eq!(redelegated, want);
    // Only the ID counter is new.
    assert_eq!(store_len(&storage), empty + 1);
}

fn store_len(storage: &dyn Storage) -> usize {
    storage.range(None, None, Order::Ascending).count()
}

#[test]
fn a_power_index_that_disagrees_with_the_record_is_an_error() {
    let mut storage = five_validators();
    let operator = ValAddr(vec![5; 20]);
    let mut validator = state::must_validator(&storage, &operator).unwrap();
    validator.tokens += Uint128::new(POWER_REDUCTION);
    state::set_validator(&mut storage, &validator);
    end_block(&mut ctx(&mut storage, 1, 1)).unwrap_err();
}

/// Counts the records a block reads, including those it iterates, and writes.
struct Counted {
    inner: MockStorage,
    reads: Rc<Cell<usize>>,
    writes: usize,
}

impl Storage for Counted {
    fn get(&self, key: &[u8]) -> Option<Vec<u8>> {
        self.reads.set(self.reads.get() + 1);
        self.inner.get(key)
    }

    fn range<'a>(
        &'a self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> Box<dyn Iterator<Item = (Vec<u8>, Vec<u8>)> + 'a> {
        let reads = self.reads.clone();
        Box::new(
            self.inner
                .range(start, end, order)
                .inspect(move |_| reads.set(reads.get() + 1)),
        )
    }

    fn set(&mut self, key: &[u8], value: &[u8]) {
        self.writes += 1;
        self.inner.set(key, value);
    }

    fn remove(&mut self, key: &[u8]) {
        self.writes += 1;
        self.inner.remove(key);
    }
}

/// Reads and writes of one block with `due` unbondings and as many
/// redelegations to finish, each at its own time.
fn cost_with_backlog(due: u32) -> (usize, usize) {
    let mut inner = five_validators();
    end_block(&mut ctx(&mut inner, 1, 1)).unwrap();
    let (src, dst) = (ValAddr(vec![4; 20]), ValAddr(vec![5; 20]));
    let mut begin = ctx(&mut inner, 2, 2);
    for id in 0..due {
        let delegator = AccAddr(id.to_be_bytes().repeat(5));
        let done = Timestamp::from_nanos(10 + id as u64);
        let amount = Uint128::new(5);
        unbond(&mut begin, delegator.clone(), src.clone(), done, amount);
        redelegate(
            &mut begin,
            delegator,
            src.clone(),
            dst.clone(),
            done,
            amount,
        );
    }
    let mut storage = Counted {
        inner,
        reads: Rc::default(),
        writes: 0,
    };
    end_block(&mut ctx(&mut storage, 3, 1_000_000)).unwrap();
    (storage.reads.get(), storage.writes)
}

#[test]
fn the_cost_of_a_block_does_not_grow_with_the_backlog() {
    let (reads, writes) = cost_with_backlog(100);
    assert!(reads > 200 && writes > 200);
    assert_eq!(cost_with_backlog(1_000), (reads, writes));
}
