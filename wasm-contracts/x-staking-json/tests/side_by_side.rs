//! Sends the same random calls to x-staking and to this crate. Both must give
//! the same effects, errors and query answers.
//!
//! `UPDATE_FIXTURE=1 cargo test -p x-staking-json` rewrites
//! `testdata/stores.json`, which holds both stores after one of the runs. The
//! Go package `convert` turns the first into the second in its own test.
use std::collections::{BTreeMap, BTreeSet};

use base64::{engine::general_purpose::STANDARD, Engine};
use nibiru_std::cw::testing::MockStorage;
use nibiru_std::cw::{Order, Storage};
use serde_json::{json, Value};
use x_staking::types::{cons_addr, AccAddr, ValAddr};

/// The address registered for x/slashing.
const SLASHING: &str = "nibi1zyg3zyg3zyg3zyg3zyg3zyg3zyg3zyg3kcnmmu";

enum Call {
    Instantiate(Value),
    Execute(String, Value),
    Sudo(Value),
}

struct Block {
    height: u64,
    nanos: u64,
}

macro_rules! side {
    ($name:ident, $contract:ident) => {
        mod $name {
            use nibiru_std::cw::testing::{
                mock_env, mock_info, MockApi, MockQuerier,
            };
            use nibiru_std::cw::{
                to_json_binary, ContractResult, Deps, DepsMut, Env,
                QuerierWrapper, Storage, SystemResult, Timestamp,
            };
            use nibiru_std::storage_txn::transactional;
            use nibiru_std::xcontract::HostQuery;
            use serde_json::{from_value, to_value, Value};
            use $contract::contract;

            use super::{Block, Call, SLASHING};

            fn querier() -> MockQuerier<HostQuery> {
                MockQuerier::new(&[]).with_custom_handler(|_| {
                    let answer = to_json_binary(SLASHING).unwrap();
                    SystemResult::Ok(ContractResult::Ok(answer))
                })
            }

            fn env(block: &Block) -> Env {
                let mut env = mock_env();
                env.block.height = block.height;
                env.block.time = Timestamp::from_nanos(block.nanos);
                env
            }

            /// Keeps no writes when the call fails, as on chain.
            pub fn call(
                storage: &mut dyn Storage,
                block: &Block,
                call: &Call,
            ) -> Result<Value, String> {
                transactional(storage, |storage, _| {
                    let querier = querier();
                    let api = MockApi::default();
                    let env = env(block);
                    let deps = DepsMut {
                        storage,
                        api: &api,
                        querier: QuerierWrapper::new(&querier),
                    };
                    let result = match call {
                        Call::Instantiate(msg) => contract::instantiate(
                            deps,
                            env,
                            mock_info("host", &[]),
                            from_value(msg.clone()).unwrap(),
                        )
                        .map(|response| to_value(response).unwrap()),
                        Call::Execute(sender, msg) => contract::execute(
                            deps,
                            env,
                            mock_info(sender, &[]),
                            from_value(msg.clone()).unwrap(),
                        )
                        .map(|response| to_value(response).unwrap()),
                        Call::Sudo(msg) => contract::sudo(
                            deps,
                            env,
                            from_value(msg.clone()).unwrap(),
                        )
                        .map(|response| to_value(response).unwrap()),
                    };
                    result.map_err(|e| e.to_string())
                })
            }

            pub fn query(storage: &dyn Storage, msg: &Value) -> Value {
                let querier = querier();
                let deps = Deps {
                    storage,
                    api: &MockApi::default(),
                    querier: QuerierWrapper::new(&querier),
                };
                let block = Block {
                    height: 1,
                    nanos: 1,
                };
                let msg = from_value(msg.clone()).unwrap();
                let answer = contract::query(deps, env(&block), msg).unwrap();
                serde_json::from_slice(&answer).unwrap()
            }
        }
    };
}
side!(protobuf, x_staking);
side!(json, x_staking_json);

/// SplitMix64.
struct Random(u64);

impl Random {
    fn below(&mut self, limit: u64) -> u64 {
        self.0 = self.0.wrapping_add(0x9e37_79b9_7f4a_7c15);
        let mut z = self.0;
        z = (z ^ (z >> 30)).wrapping_mul(0xbf58_476d_1ce4_e5b9);
        z = (z ^ (z >> 27)).wrapping_mul(0x94d0_49bb_1331_11eb);
        (z ^ (z >> 31)) % limit
    }

    /// Every third account is a contract, whose address has 32 bytes.
    fn account(&mut self, index: u64) -> Vec<u8> {
        let size = if index % 3 == 2 { 32 } else { 20 };
        (0..size).map(|_| self.below(256) as u8).collect()
    }
}

struct Run {
    random: Random,
    protobuf: MockStorage,
    json: MockStorage,
    block: Block,
    operators: Vec<(ValAddr, [u8; 32])>,
    delegators: Vec<AccAddr>,
    /// Delegations made so far, as delegator and validator.
    delegated: Vec<(String, ValAddr)>,
    /// Unbondings started so far, with their height.
    unbonded: Vec<(String, ValAddr, u64)>,
    /// Successful calls by kind.
    succeeded: BTreeMap<&'static str, usize>,
}

fn params(max_validators: u64) -> Value {
    json!({
        "unbonding_time": "30000000000",
        "max_validators": max_validators,
        "max_entries": 7,
        "historical_entries": 10_000,
        "bond_denom": "unibi",
        "min_commission_rate": "0.010000000000000000",
    })
}

impl Run {
    fn new(seed: u64) -> Self {
        let mut random = Random(seed);
        let operators: Vec<_> = (0..9)
            .map(|i| (ValAddr(random.account(i)), [i as u8 + 1; 32]))
            .collect();
        let mut delegators: Vec<_> =
            (0..6).map(|i| AccAddr(random.account(i))).collect();
        // Operators also delegate to themselves.
        delegators.extend(operators.iter().map(|(op, _)| op.account()));
        let mut run = Self {
            random,
            protobuf: MockStorage::new(),
            json: MockStorage::new(),
            block: Block {
                height: 1,
                nanos: 1_700_000_000_000_000_001,
            },
            operators,
            delegators,
            delegated: vec![],
            unbonded: vec![],
            succeeded: BTreeMap::new(),
        };
        let msg = json!({ "params": params(4) });
        run.call("instantiate", Call::Instantiate(msg));
        run
    }

    fn call(&mut self, kind: &'static str, call: Call) -> bool {
        let want = protobuf::call(&mut self.protobuf, &self.block, &call);
        let got = json::call(&mut self.json, &self.block, &call);
        assert_eq!(got, want, "{kind} at height {}", self.block.height);
        *self.succeeded.entry(kind).or_default() += usize::from(want.is_ok());
        want.is_ok()
    }

    fn operator(&mut self) -> (ValAddr, [u8; 32]) {
        let index = self.random.below(self.operators.len() as u64);
        self.operators[index as usize].clone()
    }

    fn random_call(&mut self) {
        let (mut operator, pubkey) = self.operator();
        let (other, _) = self.operator();
        let index = self.random.below(self.delegators.len() as u64);
        let mut delegator = self.delegators[index as usize].to_string();
        // Few distinct amounts, so that validators often tie in power.
        let amounts = [700, 333_333, 1_000_000, 1_000_000, 1_999_999, 3_000_000];
        let amount = json!({
            "denom": "unibi",
            "amount": amounts[self.random.below(6) as usize].to_string(),
        });
        let past = self.random.below(12).min(self.block.height - 1);
        let mut past_height = self.block.height - past;
        let cons_addr = cons_addr(&pubkey);
        let description = |moniker: &str| {
            json!({
                "moniker": moniker, "identity": "", "website": "",
                "security_contact": "", "details": "[do-not-modify]",
            })
        };
        let roll = self.random.below(24);
        // Mostly take stake back from where there is some.
        if (9..=15).contains(&roll) && self.random.below(4) > 0 {
            let count = self.delegated.len() as u64;
            if count > 0 {
                let index = self.random.below(count) as usize;
                (delegator, operator) = self.delegated[index].clone();
            }
        }
        if (16..=17).contains(&roll) {
            let recent = self.unbonded.len().min(4) as u64;
            if recent > 0 {
                let back = 1 + self.random.below(recent) as usize;
                (delegator, operator, past_height) =
                    self.unbonded[self.unbonded.len() - back].clone();
            }
        }
        let pair = (delegator.clone(), operator.clone());
        let (kind, call) = match roll {
            0..=2 => (
                "create_validator",
                Call::Execute(
                    operator.account().to_string(),
                    json!({"create_validator": {
                        "description": description("Ωλ <b>&\"\\\n\u{1}"),
                        "commission": {
                            "rate": "0.050000000000000000",
                            "max_rate": "0.200000000000000000",
                            "max_change_rate": "0.010000000000000000",
                        },
                        "min_self_delegation": "500",
                        "pubkey": STANDARD.encode(pubkey),
                        "value": amount,
                    }}),
                ),
            ),
            3..=8 => (
                "delegate",
                Call::Execute(
                    delegator,
                    json!({"delegate": {
                        "validator": operator, "amount": amount,
                    }}),
                ),
            ),
            9..=12 => (
                "undelegate",
                Call::Execute(
                    delegator,
                    json!({"undelegate": {
                        "validator": operator, "amount": amount,
                    }}),
                ),
            ),
            13..=15 => (
                "begin_redelegate",
                Call::Execute(
                    delegator,
                    json!({"begin_redelegate": {
                        "validator_src": operator,
                        "validator_dst": other,
                        "amount": amount,
                    }}),
                ),
            ),
            16..=17 => (
                "cancel_unbonding_delegation",
                Call::Execute(
                    delegator,
                    json!({"cancel_unbonding_delegation": {
                        "validator": operator,
                        "amount": amount,
                        "creation_height": past_height,
                    }}),
                ),
            ),
            18 => (
                "edit_validator",
                Call::Execute(
                    operator.account().to_string(),
                    json!({"edit_validator": {
                        "description": description("renamed"),
                        "commission_rate": null,
                        "min_self_delegation": null,
                    }}),
                ),
            ),
            19..=21 => {
                let jail = self.random.below(3) == 0;
                let factors = ["0.05", "0.333333333333333333"];
                (
                    if jail { "slash_and_jail" } else { "slash" },
                    Call::Execute(
                        SLASHING.to_string(),
                        json!({"slash": {
                            "consensus_address": STANDARD.encode(cons_addr.0),
                            "infraction_height": past_height.to_string(),
                            "power": self.random.below(4).to_string(),
                            "fraction": factors[self.random.below(2) as usize],
                            "jail": jail,
                        }}),
                    ),
                )
            }
            22 => (
                "unjail",
                Call::Execute(
                    SLASHING.to_string(),
                    json!({"unjail": {
                        "consensus_address": STANDARD.encode(cons_addr.0),
                    }}),
                ),
            ),
            _ => (
                "update_params",
                Call::Sudo(json!({
                    "update_params": params(1 + self.random.below(8)),
                })),
            ),
        };
        if self.call(kind, call) {
            match kind {
                "delegate" => self.delegated.push(pair),
                "undelegate" => {
                    self.unbonded.push((pair.0, pair.1, self.block.height))
                }
                _ => {}
            }
        }
    }

    fn block(&mut self) {
        self.block.height += 1;
        self.block.nanos += self.random.below(5_000_000_000);
        for _ in 0..self.random.below(8) {
            self.random_call();
        }
        self.call("end_block", Call::Sudo(json!({"end_block": {}})));
    }

    fn compare_queries(&self) {
        let cons_addrs: Vec<_> = self
            .operators
            .iter()
            .map(|(_, key)| cons_addr(key))
            .collect();
        let addresses: Vec<_> =
            cons_addrs.iter().map(|a| STANDARD.encode(&a.0)).collect();
        let mut queries = vec![
            json!({"params": {}}),
            json!({"tally_validators": {}}),
            json!({"consensus_status": { "addresses": addresses }}),
            json!({"validators_by_cons_addr": { "cons_addrs": cons_addrs }}),
        ];
        for (operator, _) in &self.operators {
            let account = operator.account();
            queries.push(json!({"validator": { "operator": operator }}));
            queries.push(json!({"unjail_info": { "operator": account }}));
        }
        for query in queries {
            assert_eq!(
                json::query(&self.json, &query),
                protobuf::query(&self.protobuf, &query),
                "{query}"
            );
        }
        // These two list by address. The order differs when a contract runs a
        // validator: Go's keys put shorter addresses first, and these do not.
        let mut lists = vec![json!({"last_validators": {}})];
        for delegator in &self.delegators {
            lists.push(json!({"delegator_delegations": {
                "delegator": delegator, "start_after": null, "limit": null,
            }}));
        }
        for query in lists {
            let sorted = |answer: Value| {
                let mut list = answer.as_array().unwrap().clone();
                list.sort_by_key(Value::to_string);
                list
            };
            assert_eq!(
                sorted(json::query(&self.json, &query)),
                sorted(protobuf::query(&self.protobuf, &query)),
                "{query}"
            );
        }
    }
}

#[test]
fn both_layouts_behave_the_same() {
    let runs: Vec<_> = (0..4)
        .map(|thread| {
            std::thread::spawn(move || {
                let mut succeeded = BTreeMap::new();
                for seed in 0..4 {
                    let mut run = Run::new(thread * 4 + seed);
                    for _ in 0..150 {
                        run.block();
                        if run.block.height % 5 == 0 {
                            run.compare_queries();
                        }
                    }
                    for (kind, count) in run.succeeded {
                        *succeeded.entry(kind).or_insert(0) += count;
                    }
                }
                succeeded
            })
        })
        .collect();
    let mut succeeded = BTreeMap::new();
    for run in runs {
        for (kind, count) in run.join().unwrap() {
            *succeeded.entry(kind).or_insert(0) += count;
        }
    }
    println!("{succeeded:?}");
    assert_eq!(succeeded.len(), 12);
    // Every kind of call must often get past its checks.
    assert!(
        succeeded.values().all(|count| *count >= 16),
        "{succeeded:?}"
    );
}

#[test]
fn pages_of_delegations_follow_each_other() {
    let mut run = Run::new(1);
    for _ in 0..60 {
        run.block();
    }
    let page = |delegator: &AccAddr, start_after: Option<Value>, limit| {
        let answer = json::query(
            &run.json,
            &json!({"delegator_delegations": {
                "delegator": delegator, "start_after": start_after, "limit": limit,
            }}),
        );
        answer.as_array().unwrap().clone()
    };
    let mut longest = 0;
    for delegator in &run.delegators {
        let all = page(delegator, None, 100);
        let mut paged: Vec<Value> = vec![];
        loop {
            let last = paged.last().map(|d| d["validator"].clone());
            let next = page(delegator, last, 1);
            if next.is_empty() {
                break;
            }
            paged.extend(next);
        }
        assert_eq!(paged, all);
        longest = longest.max(all.len());
    }
    assert!(longest > 1);
}

#[test]
fn the_go_converter_has_current_test_data() {
    // The first run that ends with every kind of record.
    let run = (0..100)
        .map(|seed| {
            let mut run = Run::new(seed);
            for _ in 0..60 {
                run.block();
            }
            run
        })
        .find(|run| {
            let keys = run.protobuf.range(None, None, Order::Ascending);
            keys.map(|(key, _)| key[0]).collect::<BTreeSet<_>>().len() == 16
        })
        .expect("a run with every kind of record");
    let records = |storage: &MockStorage| -> Vec<[String; 2]> {
        storage
            .range(None, None, Order::Ascending)
            .map(|(key, value)| [STANDARD.encode(key), STANDARD.encode(value)])
            .collect()
    };
    let stores = serde_json::to_string(&json!({
        "protobuf": records(&run.protobuf),
        "json": records(&run.json),
    }))
    .unwrap()
        + "\n";
    let path = concat!(env!("CARGO_MANIFEST_DIR"), "/testdata/stores.json");
    if std::env::var_os("UPDATE_FIXTURE").is_some() {
        std::fs::write(path, stores).unwrap();
        return;
    }
    assert!(
        std::fs::read_to_string(path).unwrap() == stores,
        "the layout or the logic changed: rerun with UPDATE_FIXTURE=1"
    );
}
