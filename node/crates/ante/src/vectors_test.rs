//! Replays `testdata/ante.json`, which the Go ante handler produced.

use std::collections::BTreeMap;

use nibiru_node_fees::{Error, MinGasPrice, NativeBank};
use nibiru_node_store::store_key;
use nibiru_node_types::{BlockCtx, Event, GasMeter, MemStore};
use serde::Deserialize;

use crate::{check_cosmos_tx, check_evm_tx, AnteCtx, EvmMempool, Mode, Outcome};

type Changes = BTreeMap<String, Option<String>>;

#[derive(Deserialize)]
struct File {
    initial: BTreeMap<String, String>,
    vectors: Vec<Vector>,
}

#[derive(Deserialize)]
struct JsonEvent {
    kind: String,
    attributes: Vec<(String, String)>,
}

#[derive(Deserialize)]
struct Slot {
    tx: String,
    sender: String,
    nonce: u64,
}

#[derive(Deserialize)]
struct Vector {
    name: String,
    mode: String,
    chain_id: String,
    height: u64,
    last_committed: u64,
    block_max_gas: i64,
    min_gas_prices: Vec<(String, String)>,
    pool: Vec<Slot>,
    eth_tx_index: u64,
    tx: String,
    setup: Changes,
    codespace: String,
    code: u32,
    log: String,
    gas_wanted: u64,
    gas_used: u64,
    priority: i64,
    tx_counter: u32,
    events: Vec<JsonEvent>,
    changes: Option<Changes>,
}

fn state_key(text: &str) -> Vec<u8> {
    let (store, key) = text.split_once('/').unwrap();
    store_key(store, &hex::decode(key).unwrap())
}

fn apply(state: &mut MemStore, changes: &Changes) {
    for (key, value) in changes {
        match value {
            Some(value) => {
                state.0.insert(state_key(key), hex::decode(value).unwrap())
            }
            None => state.0.remove(&state_key(key)),
        };
    }
}

fn array<const N: usize>(text: &str) -> [u8; N] {
    hex::decode(text).unwrap().try_into().unwrap()
}

fn run(v: &Vector, store: &mut MemStore) -> Outcome {
    let block = BlockCtx {
        chain_id: v.chain_id.clone(),
        height: v.height,
        time_unix_nanos: 1_700_000_000_000_000_000,
        ..Default::default()
    };
    let prices: Vec<_> = v
        .min_gas_prices
        .iter()
        .map(|(denom, price)| MinGasPrice {
            denom: denom.clone(),
            price_e18: price.parse().unwrap(),
        })
        .collect();
    let tx_bytes = hex::decode(&v.tx).unwrap();
    let ctx = AnteCtx {
        block: &block,
        mode: match v.mode.as_str() {
            "deliver" => Mode::Deliver,
            "check" => Mode::Check,
            "recheck" => Mode::Recheck,
            "simulate" => Mode::Simulate,
            mode => panic!("{mode}"),
        },
        tx_bytes: &tx_bytes,
        block_max_gas: v.block_max_gas,
        last_committed_height: v.last_committed,
        min_gas_prices: &prices,
    };
    let mut pool = EvmMempool::default();
    for slot in &v.pool {
        pool.insert(array(&slot.tx), array(&slot.sender), slot.nonce)
            .unwrap();
    }
    let tx = nibiru_node_tx::decode(&tx_bytes).unwrap();
    if tx.is_eth() {
        let eth = tx
            .eth_msg()
            .and_then(|m| m.validate(nibiru_node_tx::GasKind::Default));
        let eth = eth.unwrap_or_else(|e| panic!("{}: {e}", v.name));
        check_evm_tx(&ctx, &NativeBank, store, &pool, &eth, v.eth_tx_index)
    } else {
        check_cosmos_tx(&ctx, &NativeBank, store, &tx)
    }
}

/// Every difference is listed before the test fails. `ANTE_VECTORS` names
/// another file to replay, such as random cases.
#[test]
fn matches_the_go_ante_handler() {
    let text = match std::env::var("ANTE_VECTORS") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/ante.json").into(),
    };
    let file: File = serde_json::from_str(&text).unwrap();
    let mut initial = MemStore::default();
    let all = file
        .initial
        .into_iter()
        .map(|(k, v)| (k, Some(v)))
        .collect();
    apply(&mut initial, &all);

    let mut wrong = vec![];
    for v in &file.vectors {
        let mut before = initial.clone();
        apply(&mut before, &v.setup);
        let mut after = before.clone();
        let ran = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            run(v, &mut after)
        }));
        let Ok(Outcome { gas, result }) = ran else {
            wrong.push(format!("{}: panicked", v.name));
            continue;
        };

        let mut check = |what: &str, got: String, want: String| {
            if got != want {
                wrong.push(format!(
                    "{}: {what}\n     got {got}\n    want {want}",
                    v.name
                ));
            }
        };
        let used = (gas.used(), gas.limit());
        check(
            "gas",
            format!("{used:?}"),
            format!("{:?}", (v.gas_used, v.gas_wanted)),
        );
        let status = match &result {
            Ok(_) => String::from("/0"),
            Err(Error::Abci {
                codespace, code, ..
            }) => format!("{codespace}/{code}"),
            Err(e) => e.to_string(),
        };
        let log = result
            .as_ref()
            .err()
            .map_or(String::new(), |e| e.to_string());
        if status != format!("{}/{}", v.codespace, v.code) {
            check(
                "code",
                format!("{status} {log}"),
                format!("{}/{} {}", v.codespace, v.code, v.log),
            );
        }
        let Ok(admitted) = result else { continue };
        if v.code != 0 {
            continue;
        }
        check(
            "priority",
            admitted.priority.to_string(),
            v.priority.to_string(),
        );
        check(
            "tx counter",
            admitted.tx_counter.to_string(),
            v.tx_counter.to_string(),
        );
        let events: Vec<Event> = v
            .events
            .iter()
            .map(|e| Event {
                kind: e.kind.clone(),
                attributes: e.attributes.clone(),
            })
            .collect();
        check(
            "events",
            format!("{:#?}", admitted.events),
            format!("{events:#?}"),
        );
        // The EVM checks write only in a block, and Go drops the rest too.
        let mut want = before;
        apply(&mut want, v.changes.as_ref().unwrap());
        after
            .0
            .retain(|k, _| !k.starts_with(&store_key("transient_bank", b"")));
        for key in after.0.keys().chain(want.0.keys()) {
            let (got, want) = (after.0.get(key), want.0.get(key));
            if got != want {
                let text =
                    |v: Option<&Vec<u8>>| v.map_or("absent".into(), hex::encode);
                check(
                    &format!("record {}", hex::encode(key)),
                    text(got),
                    text(want),
                );
            }
        }
    }
    let count = wrong.len();
    assert!(
        wrong.is_empty(),
        "{count} differences\n{}",
        wrong.join("\n")
    );
}

/// The sudo contract holds the same list as JSON. Whoever was exempt through
/// the module's record must be exempt through the contract's.
#[test]
fn exempts_the_same_transactions_through_the_sudo_contract() {
    use nibiru_std::proto::nibiru::sudo::ZeroGasActors;
    use prost::Message;

    let file: File =
        serde_json::from_str(include_str!("../testdata/ante.json")).unwrap();
    let mut initial = MemStore::default();
    let all = file
        .initial
        .into_iter()
        .map(|(k, v)| (k, Some(v)))
        .collect();
    apply(&mut initial, &all);
    let module = state_key("sudo/020000000000000000");
    let outcome = |v: &Vector, mut state: MemStore| {
        run(v, &mut state)
            .result
            .map(|a| a.zero_gas)
            .map_err(|e| match e {
                Error::Abci { code, .. } => code,
                Error::Node(e) => panic!("{}: {e}", v.name),
            })
    };
    let mut exempt = 0;
    for v in &file.vectors {
        let mut state = initial.clone();
        apply(&mut state, &v.setup);
        let want = outcome(v, state.clone());
        let Some(record) = state.0.remove(&module) else {
            continue;
        };
        let actors = ZeroGasActors::decode(record.as_slice()).unwrap();
        let contract = [7; 32];
        state
            .0
            .insert(store_key("wasm", b"\x11x/sudo"), contract.to_vec());
        state.0.insert(
            store_key(
                "wasm",
                &[&[3u8][..], &contract[..], b"zero_gas_actors"].concat(),
            ),
            serde_json::to_vec(&actors).unwrap(),
        );
        exempt += usize::from(want == Ok(true));
        assert_eq!(outcome(v, state), want, "{}", v.name);
    }
    assert!(exempt > 0);
}
