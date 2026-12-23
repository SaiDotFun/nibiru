//! Gas, storage and time per operation of `x-bank` and `x-bank-json` in the
//! real VM. Prints a Markdown table.
//!
//! ```text
//! cargo build --release --target wasm32-unknown-unknown --lib -p x-bank -p x-bank-json
//! cargo run --release -p x-bank-json --example compare -- \
//!     target/wasm32-unknown-unknown/release/x_bank{,_json}.wasm
//! ```
//!
//! Gas is Cosmos gas: VM instructions, plus the store prices of the Go node
//! with its 33-byte contract prefix on every key. Time excludes the database,
//! because records sit in memory.

use std::collections::BTreeMap;
use std::ops::Bound;
use std::time::Instant;

use cosmwasm_vm::testing::{mock_env, mock_info, MockApi, MockQuerier};
use cosmwasm_vm::{
    call_instantiate_raw, call_query_raw, call_sudo_raw, Backend,
    BackendResult, GasInfo, Instance, InstanceOptions, Size, Storage,
};
use nibiru_std::cw::{Order, Record};
use serde_json::{json, Value};

/// CosmWasm gas in one Cosmos gas.
const MULTIPLIER: u64 = 140_000_000;
const PREFIX: usize = 33;
const ROUNDS: usize = 2000;

#[derive(Default)]
struct Store {
    data: BTreeMap<Vec<u8>, Vec<u8>>,
    iterators: Vec<std::vec::IntoIter<Record>>,
    reads: std::cell::Cell<u64>,
    writes: u64,
    bytes: std::cell::Cell<u64>,
}

impl Store {
    fn read(&self, key: usize, value: usize, flat: u64) -> GasInfo {
        let bytes = (PREFIX + key + value) as u64;
        self.reads.set(self.reads.get() + 1);
        self.bytes.set(self.bytes.get() + bytes);
        GasInfo::with_externally_used((flat + 3 * bytes) * MULTIPLIER)
    }
}

impl Storage for Store {
    fn get(&self, key: &[u8]) -> BackendResult<Option<Vec<u8>>> {
        let value = self.data.get(key).cloned();
        let len = value.as_ref().map_or(0, Vec::len);
        (Ok(value), self.read(key.len(), len, 1000))
    }

    fn set(&mut self, key: &[u8], value: &[u8]) -> BackendResult<()> {
        let bytes = (PREFIX + key.len() + value.len()) as u64;
        self.writes += 1;
        self.bytes.set(self.bytes.get() + bytes);
        self.data.insert(key.to_vec(), value.to_vec());
        let gas = (2000 + 30 * bytes) * MULTIPLIER;
        (Ok(()), GasInfo::with_externally_used(gas))
    }

    fn remove(&mut self, key: &[u8]) -> BackendResult<()> {
        self.writes += 1;
        self.data.remove(key);
        (Ok(()), GasInfo::with_externally_used(1000 * MULTIPLIER))
    }

    fn scan(
        &mut self,
        start: Option<&[u8]>,
        end: Option<&[u8]>,
        order: Order,
    ) -> BackendResult<u32> {
        let low = start.map_or(Bound::Unbounded, Bound::Included);
        let high = end.map_or(Bound::Unbounded, Bound::Excluded);
        // Bounded, because no query here asks for more than 100 records.
        let own = |(k, v): (&Vec<u8>, &Vec<u8>)| (k.clone(), v.clone());
        let range = self.data.range::<[u8], _>((low, high));
        let records: Vec<_> = match order {
            Order::Ascending => range.take(101).map(own).collect(),
            Order::Descending => range.rev().take(101).map(own).collect(),
        };
        self.iterators.push(records.into_iter());
        (Ok(self.iterators.len() as u32 - 1), GasInfo::free())
    }

    fn next(&mut self, id: u32) -> BackendResult<Option<Record>> {
        let record = self.iterators[id as usize].next();
        let gas = match &record {
            Some((key, value)) => self.read(key.len(), value.len(), 30),
            None => GasInfo::free(),
        };
        (Ok(record), gas)
    }
}

type Vm = Instance<MockApi, Store, MockQuerier>;

fn address(n: u32) -> String {
    use bech32::ToBase32;
    // Spread over the key space, as real addresses are.
    let raw: Vec<u8> = (0..5u32)
        .flat_map(|i| (n * 5 + i).wrapping_mul(2654435761).to_be_bytes())
        .collect();
    bech32::encode("nibi", raw.to_base32(), bech32::Variant::Bech32).unwrap()
}

fn load(path: &str) -> Vm {
    let backend = Backend {
        api: MockApi::default(),
        storage: Store::default(),
        querier: MockQuerier::new(&[]),
    };
    let options = InstanceOptions {
        gas_limit: u64::MAX / 2,
        print_debug: false,
    };
    let code = std::fs::read(path).expect("read contract");
    let mut vm =
        Instance::from_code(&code, backend, options, Some(Size::mebi(256)))
            .expect("load contract");
    let coins = json!([
        {"denom": USDC, "amount": "500000000000"},
        {"denom": "unibi", "amount": "123456789012"},
    ]);
    let holders = |range: std::ops::Range<u32>| -> Vec<Value> {
        range
            .map(|n| json!({"address": address(n), "coins": coins}))
            .collect()
    };
    let msg = json!({
        "policy": {
            "authority": address(0), "default_send_enabled": true,
            "send_enabled": {},
            // Mainnet blocks its module accounts, about this many.
            "blocked": (900..920).map(address).collect::<Vec<_>>(),
        },
        "minters": [{"name": "evm", "minter": {
            "account": address(1), "denoms": ["*"], "mint": true, "burn": true,
        }}],
        "genesis": {
            "balances": holders(0..500), "supply": [],
            "metadata": [{
                "description": "Bridged USDC on Nibiru",
                "denom_units": [
                    {"denom": USDC, "exponent": 0, "aliases": []},
                    {"denom": "USDC", "exponent": 6, "aliases": []},
                ],
                "base": USDC, "display": "USDC", "name": "USD Coin",
                "symbol": "USDC", "uri": "", "uri_hash": "",
            }],
            "wei": (0..500).map(|n| json!({
                "address": address(n), "wei": "123456789012",
            })).collect::<Vec<_>>(),
        },
    });
    let env = serde_json::to_vec(&mock_env()).unwrap();
    let info = serde_json::to_vec(&mock_info(&address(0), &[])).unwrap();
    let answer =
        call_instantiate_raw(&mut vm, &env, &info, msg.to_string().as_bytes());
    accept(&answer.expect("instantiate"));
    vm
}

const USDC: &str = "erc20/0x0829F361A05D993d5CEb035cA6DF3446b060970b";

fn accept(answer: &[u8]) {
    let answer: Value = serde_json::from_slice(answer).unwrap();
    assert!(answer.get("ok").is_some(), "{answer}");
}

struct Cost {
    total: u64,
    vm: u64,
    reads: u64,
    writes: u64,
    bytes: u64,
    micros: f64,
}

/// Runs the operation between changing accounts. Counters are means and time
/// is the median.
fn measure(vm: &mut Vm, op: &dyn Fn(u32) -> (bool, Value)) -> Cost {
    let env = serde_json::to_vec(&mock_env()).unwrap();
    vm.with_storage(|store| {
        store.reads.set(0);
        store.bytes.set(0);
        store.writes = 0;
        Ok(())
    })
    .unwrap();
    let before = vm.create_gas_report();
    let mut times = vec![];
    for round in 0..ROUNDS {
        let (query, msg) = op(round as u32);
        let msg = msg.to_string();
        let start = Instant::now();
        let answer = if query {
            call_query_raw(vm, &env, msg.as_bytes())
        } else {
            call_sudo_raw(vm, &env, msg.as_bytes())
        };
        times.push(start.elapsed());
        accept(&answer.expect("call"));
    }
    times.sort();
    let after = vm.create_gas_report();
    let mean = |sum: u64| sum / ROUNDS as u64;
    let internal = after.used_internally - before.used_internally;
    let external = after.used_externally - before.used_externally;
    let mut cost = Cost {
        total: mean((internal + external) / MULTIPLIER),
        vm: mean(internal / MULTIPLIER),
        reads: 0,
        writes: 0,
        bytes: 0,
        micros: times[ROUNDS / 2].as_secs_f64() * 1e6,
    };
    vm.with_storage(|store| {
        store.iterators.clear();
        cost.reads = mean(store.reads.get());
        cost.writes = mean(store.writes);
        cost.bytes = mean(store.bytes.get());
        Ok(())
    })
    .unwrap();
    cost
}

fn main() {
    let paths: Vec<String> = std::env::args().skip(1).collect();
    assert_eq!(paths.len(), 2, "pass the two contracts, x-bank first");
    let from = |n: u32| address(n % 500);
    let to = |n: u32| address((n * 7 + 3) % 500);
    let coins = |denom: &str| json!([{"denom": denom, "amount": "1000"}]);
    type Op<'a> = (&'a str, Box<dyn Fn(u32) -> (bool, Value) + 'a>);
    let ops: Vec<Op> = vec![
        (
            "send unibi",
            Box::new(|n| {
                (
                    false,
                    json!({"send": {
            "from": from(n), "to": to(n), "amount": coins("unibi")}}),
                )
            }),
        ),
        (
            "send USDC",
            Box::new(|n| {
                (
                    false,
                    json!({"send": {
            "from": from(n), "to": to(n), "amount": coins(USDC)}}),
                )
            }),
        ),
        (
            "send USDC to a new holder",
            Box::new(|n| {
                (
                    false,
                    json!({"send": {
            "from": from(n), "to": address(10_000 + n),
            "amount": coins(USDC)}}),
                )
            }),
        ),
        (
            "pay fee",
            Box::new(|n| {
                (
                    false,
                    json!({"pay_fee": {
            "payer": from(n), "amount": coins("unibi")}}),
                )
            }),
        ),
        (
            "EVM transfer below one unibi",
            Box::new(|n| {
                (
                    false,
                    json!({
            "change_wei": {"changes": [
                {"sub": {"address": from(n), "wei": "1000"}},
                {"add": {"address": to(n), "wei": "1000"}}]}}),
                )
            }),
        ),
        (
            "EVM transfer of 1.5 unibi",
            Box::new(|n| {
                (
                    false,
                    json!({
            "change_wei": {"changes": [
                {"sub": {"address": from(n), "wei": "1500000000000"}},
                {"add": {"address": to(n), "wei": "1500000000000"}}]}}),
                )
            }),
        ),
        (
            "mint to an account",
            Box::new(|n| {
                (
                    false,
                    json!({"mint": {
            "minter": "evm", "amount": coins(USDC), "to": to(n)}}),
                )
            }),
        ),
        (
            "query balance",
            Box::new(|n| {
                (
                    true,
                    json!({"balance": {
            "address": from(n), "denom": USDC}}),
                )
            }),
        ),
        (
            "query wei balance",
            Box::new(|n| {
                (
                    true,
                    json!({"wei_balance": {
            "address": from(n)}}),
                )
            }),
        ),
        (
            "query metadata",
            Box::new(|_| {
                (
                    true,
                    json!({"metadata": {
            "denom": USDC}}),
                )
            }),
        ),
        (
            "query 100 holders",
            Box::new(|_| {
                (
                    true,
                    json!({"holders": {
            "denom": USDC}}),
                )
            }),
        ),
    ];
    let mut vms = [load(&paths[0]), load(&paths[1])];
    println!("| Operation | Design | Gas | VM gas | Reads | Writes | Bytes | Median us |");
    println!("|---|---|--:|--:|--:|--:|--:|--:|");
    for (name, op) in &ops {
        for (vm, design) in vms.iter_mut().zip(["A", "B"]) {
            let c = measure(vm, op);
            println!(
                "| {name} | {design} | {} | {} | {} | {} | {} | {:.1} |",
                c.total, c.vm, c.reads, c.writes, c.bytes, c.micros
            );
        }
    }
}
