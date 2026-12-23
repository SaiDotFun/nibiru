//! Compares the two x-staking storage layouts in the real Wasm VM.
//!
//! Both contracts start from the same validators and delegations and get the
//! same calls, and must return the same bytes. For each kind of call this
//! prints the averages: storage reads and writes, bytes, SDK gas and time.
//!
//!     cargo run --release -- x_staking.wasm x_staking_json.wasm
use std::collections::BTreeMap;
use std::ops::Bound;
use std::time::{Duration, Instant};

use base64::{engine::general_purpose::STANDARD, Engine};
use cosmwasm_vm::testing::{MockApi, MockQuerier};
use cosmwasm_vm::{
    call_execute_raw, call_query_raw, call_sudo_raw, Backend, BackendError,
    BackendResult, GasInfo, Instance, InstanceOptions, Size, Storage,
};
use nibiru_std::cw::testing::{mock_env, MockStorage};
use nibiru_std::cw::{
    to_json_binary, ContractResult, Order, Record, Storage as _, SystemResult,
    Timestamp,
};
use nibiru_std::legacy_dec::LegacyDec;
use nibiru_std::xcontract::HostQuery;
use serde_json::{json, to_vec, Value};

const VALIDATORS: u32 = 100;
const DELEGATORS: u32 = 50_000;
/// Calls of each kind, each for another delegator.
const CALLS: u32 = 300;
const GAS_LIMIT: u64 = u64::MAX / 4;
/// CosmWasm gas per SDK gas, from x/wasm/types/gas_register.go.
const GAS_MULTIPLIER: f64 = 140_000_000.0;
/// The address registered for x/slashing.
const SLASHING: &str = "nibi1zyg3zyg3zyg3zyg3zyg3zyg3zyg3zyg3kcnmmu";
/// Every contract key starts with one byte and the contract's address.
const STORE_PREFIX: u64 = 33;

#[derive(Clone, Copy, Default)]
struct Cost {
    reads: u64,
    writes: u64,
    deletes: u64,
    read_bytes: u64,
    written_bytes: u64,
    /// From KVGasConfig in lib/cosmos-sdk/store/types/gas.go.
    kv_gas: u64,
}

/// Ordered records that count each access like the SDK's gas store.
#[derive(Default)]
struct Counted {
    data: BTreeMap<Vec<u8>, Vec<u8>>,
    cost: std::cell::Cell<Cost>,
    iterators: Vec<(Bound<Vec<u8>>, Bound<Vec<u8>>, Order)>,
}

impl Counted {
    fn add(&self, change: impl FnOnce(&mut Cost)) {
        let mut cost = self.cost.get();
        change(&mut cost);
        self.cost.set(cost);
    }
}

fn ok<T>(value: T) -> BackendResult<T> {
    (Ok(value), GasInfo::free())
}

impl Storage for Counted {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        let value = self.data.get(key).cloned();
        let len = value.as_ref().map_or(0, Vec::len) as u64;
        self.add(|cost| {
            cost.reads += 1;
            cost.read_bytes += len;
            cost.kv_gas += 1000 + 3 * (STORE_PREFIX + key.len() as u64 + len);
        });
        ok(value)
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        let bound = |key: Option<&[u8]>, wrap: fn(Vec<u8>) -> Bound<Vec<u8>>| {
            key.map_or(Bound::Unbounded, |key| wrap(key.to_vec()))
        };
        let start = bound(start, Bound::Included);
        self.iterators
            .push((start, bound(end, Bound::Excluded), order));
        ok(self.iterators.len() as u32 - 1)
    }

    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        let Some((start, end, order)) = self.iterators.get_mut(id as usize)
        else {
            return (
                Err(BackendError::iterator_does_not_exist(id)),
                GasInfo::free(),
            );
        };
        let mut range = self.data.range((start.clone(), end.clone()));
        let record = match order {
            Order::Ascending => range.next(),
            Order::Descending => range.next_back(),
        }
        .map(|(key, value)| (key.clone(), value.clone()));
        let Some((key, value)) = record else {
            return ok(None);
        };
        let past = Bound::Excluded(key.clone());
        match order {
            Order::Ascending => *start = past,
            Order::Descending => *end = past,
        }
        let bytes = (key.len() + value.len()) as u64;
        self.add(|cost| {
            cost.reads += 1;
            cost.read_bytes += bytes;
            cost.kv_gas += 30 + 3 * (STORE_PREFIX + bytes);
        });
        ok(Some((key, value)))
    }

    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        let bytes = (key.len() + value.len()) as u64;
        self.add(|cost| {
            cost.writes += 1;
            cost.written_bytes += bytes;
            cost.kv_gas += 2000 + 30 * (STORE_PREFIX + bytes);
        });
        self.data.insert(key.to_vec(), value.to_vec());
        ok(())
    }

    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.add(|cost| {
            cost.deletes += 1;
            cost.kv_gas += 1000;
        });
        self.data.remove(key);
        ok(())
    }
}

fn operator_bytes(index: u32) -> Vec<u8> {
    [&[0xa0; 16][..], &index.to_be_bytes()].concat()
}

/// Spread over the key space, like real addresses.
fn delegator_bytes(index: u32) -> Vec<u8> {
    let mixed = index.wrapping_mul(0x9e37_79b1);
    [&mixed.to_be_bytes()[..], &[0xb0; 12], &index.to_be_bytes()].concat()
}

/// Shares that no longer equal tokens, so amounts have all their digits.
macro_rules! seed {
    ($contract:ident) => {{
        use $contract::state;
        use $contract::types::*;

        let mut storage = MockStorage::new();
        let params = serde_json::from_value(json!({
            "unbonding_time": "1814400000000000",
            "max_validators": 100,
            "max_entries": 7,
            "historical_entries": 10_000,
            "bond_denom": "unibi",
            "min_commission_rate": "0.05",
        }))
        .unwrap();
        state::set_params(&mut storage, &params);
        let rate = |text: &str| text.parse::<LegacyDec>().unwrap();
        for index in 0..VALIDATORS {
            let mut pubkey = [7; 32];
            pubkey[..4].copy_from_slice(&index.to_be_bytes());
            let tokens = 5_000_000_000_000u128 + 12_345_678 * index as u128;
            let mut validator = Validator::new(
                ValAddr(operator_bytes(index)),
                pubkey,
                Description {
                    moniker: "A Nibiru Validator".to_string(),
                    identity: "6783E9F948541962".to_string(),
                    website: "https://validator.example.com".to_string(),
                    security_contact: "security@example.com".to_string(),
                    details: "Runs nodes on many networks. ".repeat(4),
                },
                Commission {
                    commission_rates: CommissionRates {
                        rate: rate("0.05"),
                        max_rate: rate("0.2"),
                        max_change_rate: rate("0.01"),
                    },
                    update_time: Timestamp::from_seconds(1_700_000_000),
                },
                1u128.into(),
            );
            validator.status = BondStatus::Bonded;
            validator.tokens = tokens.into();
            validator.delegator_shares = LegacyDec::from_int(tokens)
                .mul(rate("1.000100010001000100"))
                .unwrap();
            state::set_validator(&mut storage, &validator);
            state::set_cons_addr_index(&mut storage, &validator);
            state::set_power_index(&mut storage, &validator).unwrap();
            let power = Some(validator.potential_power().unwrap());
            state::set_last_validator_power(
                &mut storage,
                &validator.operator,
                power,
            );
        }
        for index in 0..DELEGATORS {
            let shares = 1_000_000_000u128 + 987_654_321 * index as u128 / 7;
            let delegation = Delegation {
                delegator: AccAddr(delegator_bytes(index)),
                validator: ValAddr(operator_bytes(index % VALIDATORS)),
                shares: LegacyDec::from_int(shares)
                    .mul(rate("1.000100010001000100"))
                    .unwrap(),
            };
            state::set_delegation(&mut storage, &delegation);
        }
        storage
    }};
}

enum Entry {
    Execute(String),
    Sudo,
    Query,
}

struct Side {
    instance: Instance<MockApi, Counted, MockQuerier<HostQuery>>,
    env: Vec<u8>,
}

struct Sample {
    cost: Cost,
    wasm_gas: u64,
    time: Duration,
    answer: Vec<u8>,
}

impl Side {
    fn new(path: &str, seeded: MockStorage) -> Self {
        let wasm = std::fs::read(path).expect("read the contract");
        println!("{path}: {} bytes", wasm.len());
        let mut storage = Counted::default();
        for (key, value) in seeded.range(None, None, Order::Ascending) {
            storage.data.insert(key, value);
        }
        let bytes: usize =
            storage.data.iter().map(|(k, v)| k.len() + v.len()).sum();
        println!("  {} records, {bytes} bytes", storage.data.len());
        let backend = Backend {
            api: MockApi::default(),
            storage,
            querier: MockQuerier::new(&[]).with_custom_handler(|_| {
                let answer = to_json_binary(SLASHING).unwrap();
                SystemResult::Ok(ContractResult::Ok(answer))
            }),
        };
        let options = InstanceOptions {
            gas_limit: GAS_LIMIT,
            print_debug: false,
        };
        let memory = Some(Size::mebi(32));
        let instance =
            Instance::from_code(&wasm, backend, options, memory).unwrap();
        let mut side = Self {
            instance,
            env: vec![],
        };
        side.set_block(1, 0);
        side
    }

    fn set_block(&mut self, height: u64, second: u32) {
        let mut env = mock_env();
        env.block.height = height;
        env.block.time = Timestamp::from_seconds(
            1_800_000_000 + height * 1000 + u64::from(second),
        );
        self.env = to_vec(&env).unwrap();
    }

    fn call(&mut self, entry: &Entry, msg: &Value) -> Sample {
        let msg = to_vec(msg).unwrap();
        self.instance
            .with_storage(|storage| {
                storage.cost.set(Cost::default());
                storage.iterators.clear();
                Ok(())
            })
            .unwrap();
        let gas = self.instance.get_gas_left();
        let start = Instant::now();
        let answer = match entry {
            Entry::Execute(sender) => {
                let info =
                    to_vec(&json!({ "sender": sender, "funds": [] })).unwrap();
                call_execute_raw(&mut self.instance, &self.env, &info, &msg)
            }
            Entry::Sudo => call_sudo_raw(&mut self.instance, &self.env, &msg),
            Entry::Query => call_query_raw(&mut self.instance, &self.env, &msg),
        }
        .unwrap();
        let time = start.elapsed();
        let wasm_gas = gas - self.instance.get_gas_left();
        let text = String::from_utf8_lossy(&answer);
        assert!(text.starts_with("{\"ok\""), "{text}");
        let mut cost = Cost::default();
        self.instance
            .with_storage(|storage| {
                cost = storage.cost.get();
                Ok(())
            })
            .unwrap();
        Sample {
            cost,
            wasm_gas,
            time,
            answer,
        }
    }
}

fn main() {
    let args: Vec<_> = std::env::args().skip(1).collect();
    let [protobuf, json] = args.as_slice() else {
        panic!("usage: x-staking-bench x_staking.wasm x_staking_json.wasm");
    };
    let mut sides = [
        Side::new(protobuf, seed!(x_staking)),
        Side::new(json, seed!(x_staking_json)),
    ];

    use x_staking::types::{cons_addr, AccAddr, ValAddr};
    let operator = |index: u32| ValAddr(operator_bytes(index % VALIDATORS));
    let delegator = |index: u32| AccAddr(delegator_bytes(index)).to_string();
    let user = |index: u32| Entry::Execute(delegator(index));
    let amount = |n: u64| json!({ "denom": "unibi", "amount": n.to_string() });
    let mut pubkey = [7; 32];
    pubkey[..4].copy_from_slice(&[0, 0, 0, 0]);
    let slashed = cons_addr(&pubkey);

    type Make<'a> = Box<dyn Fn(u32) -> (Entry, Value) + 'a>;
    let calls: Vec<(&str, u64, u32, Make)> = vec![
        (
            "delegate, new",
            2,
            CALLS,
            Box::new(|i| {
                (
                    user(DELEGATORS + i),
                    json!({"delegate": {
                        "validator": operator(i), "amount": amount(5_000_000),
                    }}),
                )
            }),
        ),
        (
            "delegate, more",
            2,
            CALLS,
            Box::new(|i| {
                (
                    user(i),
                    json!({"delegate": {
                        "validator": operator(i), "amount": amount(5_000_000),
                    }}),
                )
            }),
        ),
        (
            "undelegate",
            3,
            CALLS,
            Box::new(|i| {
                (
                    user(i),
                    json!({"undelegate": {
                        "validator": operator(i), "amount": amount(3_000_000),
                    }}),
                )
            }),
        ),
        (
            "undelegate, 300 in the same block",
            3,
            CALLS,
            Box::new(|i| {
                (
                    user(i + 2000),
                    json!({"undelegate": {
                        "validator": operator(i), "amount": amount(3_000_000),
                    }}),
                )
            }),
        ),
        (
            "undelegate, 2nd entry",
            4,
            CALLS,
            Box::new(|i| {
                (
                    user(i),
                    json!({"undelegate": {
                        "validator": operator(i), "amount": amount(1_000_000),
                    }}),
                )
            }),
        ),
        (
            "cancel unbonding",
            5,
            CALLS,
            Box::new(|i| {
                (
                    user(i),
                    json!({"cancel_unbonding_delegation": {
                        "validator": operator(i), "amount": amount(1_000_000),
                        "creation_height": 4,
                    }}),
                )
            }),
        ),
        (
            "redelegate",
            6,
            CALLS,
            Box::new(|i| {
                (
                    user(i + 1000),
                    json!({"begin_redelegate": {
                        "validator_src": operator(i), "validator_dst": operator(i + 1),
                        "amount": amount(2_000_000),
                    }}),
                )
            }),
        ),
        (
            "edit validator",
            7,
            VALIDATORS,
            Box::new(|i| {
                let sender = operator(i).account().to_string();
                (
                    Entry::Execute(sender),
                    json!({"edit_validator": {
                        "description": {
                            "moniker": "Renamed", "identity": "[do-not-modify]",
                            "website": "[do-not-modify]", "details": "[do-not-modify]",
                            "security_contact": "[do-not-modify]",
                        },
                        "commission_rate": null, "min_self_delegation": null,
                    }}),
                )
            }),
        ),
        (
            "slash, 3 unbonding + 3 redelegating",
            8,
            20,
            Box::new(|_| {
                (
                    Entry::Execute(SLASHING.to_string()),
                    json!({"slash": {
                        "consensus_address": STANDARD.encode(&slashed.0),
                        "infraction_height": "2", "power": "5000000",
                        "fraction": "0.0001", "jail": false,
                    }}),
                )
            }),
        ),
        (
            "end block, no change",
            9,
            20,
            Box::new(|_| (Entry::Sudo, json!({"end_block": {}}))),
        ),
        (
            "query status of 100 voters",
            9,
            20,
            Box::new(|_| {
                let addresses: Vec<_> = (0..VALIDATORS)
                    .map(|index| {
                        let mut pubkey = [7; 32];
                        pubkey[..4].copy_from_slice(&index.to_be_bytes());
                        STANDARD.encode(cons_addr(&pubkey).0)
                    })
                    .collect();
                (
                    Entry::Query,
                    json!({"consensus_status": {
                        "addresses": addresses,
                    }}),
                )
            }),
        ),
        (
            "query validator",
            9,
            CALLS,
            Box::new(|i| {
                (
                    Entry::Query,
                    json!({"validator": { "operator": operator(i) }}),
                )
            }),
        ),
        (
            "query delegation",
            9,
            CALLS,
            Box::new(|i| {
                (
                    Entry::Query,
                    json!({"delegation": {
                        "delegator": delegator(i), "validator": operator(i),
                    }}),
                )
            }),
        ),
        (
            "query 100 last validators",
            9,
            20,
            Box::new(|_| (Entry::Query, json!({"last_validators": {}}))),
        ),
    ];

    println!(
        "| Call | Layout | Reads | Writes | Deletes | Bytes Read | Bytes \
         Written | Storage Gas | Wasm Gas | Total Gas | Median µs |"
    );
    println!("|---|---|---|---|---|---|---|---|---|---|---|");
    for (name, height, count, make) in calls {
        let mut samples = [vec![], vec![]];
        for index in 0..count {
            let (entry, msg) = make(index);
            // Unbondings that end at the same time share one queue record.
            let second = if name.ends_with("same block") {
                0
            } else {
                index
            };
            for side in &mut sides {
                side.set_block(height, second);
            }
            // Take turns at going first.
            for turn in 0..2 {
                let which = (turn + index as usize) % 2;
                samples[which].push(sides[which].call(&entry, &msg));
            }
            let answers = samples.each_ref().map(|s| &s.last().unwrap().answer);
            assert!(answers[0] == answers[1], "{name}: answers differ");
        }
        for (layout, samples) in ["protobuf", "JSON"].into_iter().zip(&samples) {
            let mean = |pick: fn(&Sample) -> u64| {
                samples.iter().map(pick).sum::<u64>() as f64 / count as f64
            };
            let mut times: Vec<_> = samples.iter().map(|s| s.time).collect();
            times.sort();
            let storage_gas = mean(|s| s.cost.kv_gas);
            let wasm_gas = mean(|s| s.wasm_gas) / GAS_MULTIPLIER;
            println!(
                "| {name} | {layout} | {:.0} | {:.0} | {:.0} | {:.0} | {:.0} \
                 | {storage_gas:.0} | {wasm_gas:.0} | {:.0} | {:.0} |",
                mean(|s| s.cost.reads),
                mean(|s| s.cost.writes),
                mean(|s| s.cost.deletes),
                mean(|s| s.cost.read_bytes),
                mean(|s| s.cost.written_bytes),
                storage_gas + wasm_gas,
                times[times.len() / 2].as_secs_f64() * 1e6,
            );
        }
    }
}
