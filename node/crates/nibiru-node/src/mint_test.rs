//! The real x-epochs and x-mint contracts in the steps of a block, on the
//! state that a Go node recorded.

use nibiru_node_fees::{module_address, Bank, NativeBank, TxGas, U256};
use nibiru_node_store::{apply, Overlay};
use nibiru_node_types::{AnyMsg, BlockCtx, Event, KvRead, KvWrite, MemStore};
use nibiru_node_wasm_host::{
    self as wasm, encode_address, keys, proto::*, Ctx, State,
};
use nibiru_std::proto::nibiru::sudo::Sudoers;
use prost::Message;
use serde_json::{json, Value};

use super::*;
use crate::go_block_test::{code, recorded_state};
use crate::modules::sudo_key;
use crate::steps::tests::{begin, modules};

const START: i64 = 2_000_000_000_000_000_000;
const DAY_NANOS: i64 = 86_400_000_000_000;

struct Chain {
    dir: tempfile::TempDir,
    modules: Modules,
    state: MemStore,
    root: Vec<u8>,
}

fn day(identifier: &str) -> Value {
    json!({
        "identifier": identifier, "start_time_ns": START.to_string(),
        "duration_ns": DAY_NANOS.to_string(), "current_epoch": "0",
        "current_epoch_start_time_ns": "0", "epoch_counting_started": false,
        "current_epoch_start_height": "0",
    })
}

impl Chain {
    /// Inflation of 1,000,000 unibi a day.
    fn new(epochs: Vec<Value>, staking: &str, community: &str) -> Self {
        let dir = tempfile::tempdir().unwrap();
        let modules = modules(dir.path());
        modules.wasm.restore_code(&code("upgrade")).unwrap();
        let mut state = MemStore::default();
        for (key, value) in recorded_state() {
            state.set(&key, &value).unwrap();
        }
        let sudoers = state.get(&sudo_key(1)).unwrap().unwrap();
        let root = Sudoers::decode(&sudoers[..]).unwrap().root;
        let mut chain = Self {
            dir,
            modules,
            state,
            root: wasm::decode_address(&root).unwrap(),
        };
        chain.register(EPOCHS, "epochs", json!({ "epochs": epochs }));
        let account = |name| encode_address(&module_address(name));
        let mint = json!({
            "adapter": account("x-mint-adapter"),
            "inflation_account": account("inflation"),
            "state": { "period": "0", "skipped_epochs": "0", "params": {
                "polynomial_factors": ["30.000000000000000000"],
                "inflation_distribution": {
                    "staking_rewards": staking, "community_pool": community,
                    "strategic_reserves": "0.400000000000000000",
                },
                "inflation_enabled": true, "has_inflation_started": true,
                "epochs_per_period": "30", "periods_per_year": "12",
                "max_period": "96",
            } },
        });
        chain.register(MINT, "mint", mint);
        chain
    }

    fn register(&mut self, role: &str, module: &str, msg: Value) {
        let sender = encode_address(&[1; 20]);
        let store = MsgStoreCode {
            sender: sender.clone().into(),
            wasm_byte_code: code(module),
            ..Default::default()
        };
        let data = self.run("MsgStoreCode", store.encode_to_vec());
        let stored = MsgStoreCodeResponse::decode(&data[..]).unwrap();
        let msg = MsgInstantiateContract {
            sender: sender.into(),
            code_id: stored.code_id,
            label: role.into(),
            msg: msg.to_string().into_bytes(),
            ..Default::default()
        };
        let data = self.run("MsgInstantiateContract", msg.encode_to_vec());
        let new = MsgInstantiateContractResponse::decode(&data[..]).unwrap();
        let address = wasm::decode_address(&new.address).unwrap();
        self.state.set(&keys::x_contract(role), &address).unwrap();
    }

    fn run(&mut self, name: &str, value: Vec<u8>) -> Vec<u8> {
        let ctx = BlockCtx {
            chain_id: "nibiru-test".into(),
            height: 9,
            time_unix_nanos: START - 1,
            ..Default::default()
        };
        let msg = AnyMsg {
            type_url: format!("/cosmwasm.wasm.v1.{name}"),
            value,
        };
        let mut branch = Overlay::new(&self.state);
        let run = &mut State {
            store: &mut branch,
            gas: &mut TxGas::finite(1_000_000_000),
            events: &mut vec![],
        };
        let wasm = &self.modules.wasm;
        let data = wasm
            .run_message_as(&Ctx::new(&ctx), run, &[1; 20], &msg)
            .unwrap();
        let batch = branch.into_batch();
        apply(batch, &mut self.state).unwrap();
        data
    }

    fn begin(&mut self, height: u64, time: i64) -> Result<Vec<Event>> {
        begin(&self.modules, &mut self.state, height, time)
    }

    /// Unibi of the fee collector, the sudo root and the supply.
    fn unibi(&self) -> [U256; 3] {
        let of = |who: &[u8]| {
            NativeBank.balance(&self.state, who, DENOM_UNIBI).unwrap()
        };
        let supply = NativeBank.supply(&self.state, DENOM_UNIBI).unwrap();
        [of(&module_address(FEE_COLLECTOR)), of(&self.root), supply]
    }

    fn paid_since(&self, before: [U256; 3]) -> [u64; 3] {
        let now = self.unibi();
        [0, 1, 2].map(|i| (now[i] - before[i]).to::<u64>())
    }

    fn record(&self, role: &str, key: &[u8]) -> Vec<u8> {
        let address = self.state.get(&keys::x_contract(role)).unwrap();
        record_key(&address.unwrap(), key)
    }
}

fn kinds(events: &[Event]) -> Vec<&str> {
    events.iter().map(|e| e.kind.as_str()).collect()
}

fn attributes(event: &Event) -> Vec<(&str, &str)> {
    let all = event.attributes.iter();
    all.map(|(k, v)| (k.as_str(), v.as_str())).collect()
}

const END: &str = "nibiru.epochs.v1.EventEpochEnd";
const NEXT: &str = "nibiru.epochs.v1.EventEpochStart";

#[test]
fn the_end_of_a_day_mints_and_pays() {
    let epochs = vec![day("day"), day("week")];
    let mut chain =
        Chain::new(epochs, "0.600000000000000000", "0.000000000000000000");
    let before = chain.unibi();
    assert!(chain.begin(10, START - 1).unwrap().is_empty());

    let events = chain.begin(11, START).unwrap();
    assert_eq!(kinds(&events), [NEXT, NEXT]);
    let time = "\"2033-05-18T03:33:20Z\"";
    let first = [("epoch_number", "\"1\""), ("epoch_start_time", time)];
    assert_eq!(attributes(&events[0]), first);
    assert!(chain.begin(12, START + DAY_NANOS - 1).unwrap().is_empty());
    assert_eq!(chain.paid_since(before), [0; 3]);

    let events = chain.begin(13, START + DAY_NANOS).unwrap();
    assert_eq!(chain.paid_since(before), [600_000, 400_000, 1_000_000]);
    let kinds = kinds(&events);
    // Mint runs between the day's own events, and not for the week.
    let own: Vec<_> = kinds.iter().filter(|k| k.contains("poch")).collect();
    assert_eq!(own, [&END, &NEXT, &END, &NEXT]);
    assert_eq!((kinds[0], kinds[kinds.len() - 3]), (END, NEXT));
    assert_eq!(attributes(&events[0]), [("epoch_number", "\"1\"")]);
    let at = kinds.iter().position(|k| *k == "inflation").unwrap();
    assert_eq!(kinds[at + 1], NEXT);
    assert_eq!(
        attributes(&events[at]),
        [
            ("epoch_number", "1"),
            ("epoch_provisions", "1000000.000000000000000000"),
            ("amount", "1000000")
        ]
    );
    assert_eq!(
        attributes(&events[at - 1]),
        [
            ("community_pool", r#"{"denom":"unibi","amount":"0"}"#),
            ("staking_rewards", r#"{"denom":"unibi","amount":"600000"}"#),
            (
                "strategic_reserve",
                r#"{"denom":"unibi","amount":"400000"}"#
            )
        ]
    );
}

#[test]
fn a_refusal_of_the_mint_contract_does_not_stop_the_block() {
    let mut chain = Chain::new(
        vec![day("day")],
        "0.600000000000000000",
        "0.000000000000000000",
    );
    chain.begin(11, START).unwrap();
    let before = chain.unibi();
    let adapter = chain.record(MINT, b"adapter");
    let other = json!(encode_address(&[7; 20])).to_string();
    chain.state.set(&adapter, other.as_bytes()).unwrap();
    let events = chain.begin(12, START + DAY_NANOS).unwrap();
    assert_eq!(kinds(&events), [END, NEXT]);
    assert_eq!(chain.paid_since(before), [0; 3]);
}

#[test]
fn epochs_out_of_gas_leave_no_trace() {
    let many = (0..600).map(|i| day(&format!("epoch{i}"))).collect();
    let mut chain =
        Chain::new(many, "0.600000000000000000", "0.000000000000000000");
    let key = chain.record(EPOCHS, b"\0\x06epochsepoch0");
    let before = chain.state.get(&key).unwrap().unwrap();
    assert!(chain.begin(11, START).unwrap().is_empty());
    assert_eq!(chain.state.get(&key).unwrap().unwrap(), before);
}

#[test]
fn a_fault_of_this_node_stops_the_block() {
    // The coins of the community pool have no contract to go to.
    let mut chain = Chain::new(
        vec![day("day")],
        "0.500000000000000000",
        "0.100000000000000000",
    );
    chain.begin(11, START).unwrap();
    let error = chain.begin(12, START + DAY_NANOS).unwrap_err().to_string();
    assert!(error.contains("x/distribution"), "{error}");

    // The code of one contract is not on this node's disk.
    // Each case ends another day, because a failed block's writes stay here.
    let cases = [(2, &["upgrade"][..]), (3, &["upgrade", "epochs"])];
    for (days, present) in cases {
        chain.dir = tempfile::tempdir().unwrap();
        chain.modules = modules(chain.dir.path());
        for module in present {
            chain.modules.wasm.restore_code(&code(module)).unwrap();
        }
        let result = chain.begin(12, START + days * DAY_NANOS);
        assert!(matches!(result, Err(Error::Node(_))), "{result:?}");
    }
}

#[test]
#[ignore = "the committed x_mint.wasm.gz has no harvest message yet"]
fn a_harvest_pays_the_part_of_the_day_that_passed() {
    let mut chain = Chain::new(
        vec![day("day")],
        "0.600000000000000000",
        "0.000000000000000000",
    );
    chain.begin(3_598, START).unwrap();
    let before = chain.unibi();
    let noon = START + DAY_NANOS / 2;
    assert!(chain.begin(3_599, noon).unwrap().is_empty());
    let events = chain.begin(3_600, noon).unwrap();
    assert!(kinds(&events).contains(&"inflation"));
    assert_eq!(chain.paid_since(before), [300_000, 200_000, 500_000]);
    chain.begin(3_601, START + DAY_NANOS).unwrap();
    assert_eq!(chain.paid_since(before), [600_000, 400_000, 1_000_000]);
}

#[test]
fn a_harvest_needs_a_running_day() {
    let record = |started: bool| {
        let mut day = day("day");
        day["current_epoch"] = json!("7");
        day["current_epoch_start_time_ns"] = json!("100");
        day["duration_ns"] = json!("50");
        day["epoch_counting_started"] = json!(started);
        day.to_string().into_bytes()
    };
    let started = record(true);
    let at = |now| harvest_message(Some(&started), now).unwrap();
    let want = json!({ "harvest": {
        "epoch_number": "7", "elapsed_nanos": "49", "duration_nanos": "50",
    } });
    assert_eq!(at(149), Some(want));
    assert_eq!((at(100), at(150)), (None, None));
    let waiting = record(false);
    assert_eq!(harvest_message(Some(&waiting), 149).unwrap(), None);
    assert_eq!(harvest_message(None, 149).unwrap(), None);
    assert!(harvest_message(Some(b"{}"), 149).is_err());
}

#[test]
fn times_have_the_decimals_of_protobuf_json() {
    let time = |nanos| json_time(START + nanos).unwrap();
    assert_eq!(time(0), "2033-05-18T03:33:20Z");
    assert_eq!(time(120_000_000), "2033-05-18T03:33:20.120Z");
    assert_eq!(time(1_000), "2033-05-18T03:33:20.000001Z");
    assert_eq!(time(10), "2033-05-18T03:33:20.000000010Z");
}
