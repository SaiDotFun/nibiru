//! Repeats the calls that testdata/gen recorded from x/wasm and compares the
//! data, errors, events, gas and every changed record.

use std::collections::BTreeMap;
use std::path::Path;
use std::sync::Arc;

use nibiru_node_fees::{
    validate_coins, Bank, Coin, GasKv, NativeBank, TxGas, U256,
};
use nibiru_node_store::{apply, store_key, Overlay};
use nibiru_node_types::{
    AnyMsg, Batch, BlockCtx, Event, ExecResult, GasMeter, KvRead, KvWrite,
    MemStore, Module,
};
use nibiru_std::cw::{BankQuery, Binary, SystemError};
use nibiru_std::proto::cosmos::bank::v1beta1::{MsgSend, Params};
use prost::Message;
use serde::Deserialize;
use serde_json::value::RawValue;

use crate::error::{sdk, wasm, Error, Result};
use crate::proto::{
    AccessConfig, AccessType, CodeInfo, ContractInfo, MsgExecuteContract,
    MsgInstantiateContract, MsgStoreCode,
};
use crate::vm::Entry;
use crate::{
    decode_address, encode_address, gojson, wire, Chain, ChainQuery, Config,
    Ctx, RoleCaller, State, WasmHost,
};

#[derive(Deserialize)]
struct Record {
    store: String,
    key: Binary,
    value: Option<Binary>,
}

#[derive(Deserialize)]
struct Header {
    chain_id: String,
    authority: String,
    records: Vec<Record>,
}

#[derive(Deserialize)]
struct RecordedEvent {
    kind: String,
    attributes: Vec<(String, String)>,
}

#[derive(Deserialize)]
struct Step {
    name: String,
    height: u64,
    time: i64,
    tx_index: Option<u32>,
    block_gas: u64,
    gas_limit: u64,
    kind: String,
    signer: String,
    type_url: String,
    value: Binary,
    code_file: String,

    data: Option<Binary>,
    codespace: String,
    code: u32,
    log: String,
    gas_used: u64,
    events: Vec<RecordedEvent>,
    writes: Vec<Record>,
}

/// The bank messages and queries of the Go node, and nothing else.
pub(crate) struct TestChain;

impl TestChain {
    fn check_send_enabled(
        store: &mut dyn KvWrite,
        coins: &[Coin],
    ) -> Result<()> {
        let params = store.get(&store_key("bank", &[5]))?.unwrap_or_default();
        let params = Params::decode(params.as_slice()).unwrap();
        for coin in coins {
            let key = [&[4], coin.denom.as_bytes()].concat();
            let key = store_key("bank", &key);
            let end = [key.as_slice(), &[0]].concat();
            // `GasKv` charges this range like Go's `Has`.
            let set =
                store.range(Some(&key), Some(&end), false)?.next().is_some();
            assert!(!set, "no vector sets this");
            if !params.default_send_enabled {
                return Err(Error::new(
                    "bank",
                    5,
                    "send transactions are disabled",
                ));
            }
        }
        Ok(())
    }
}

impl Chain for TestChain {
    fn bank(&self) -> &dyn Bank {
        &NativeBank
    }

    fn check_transfer(
        &self,
        store: &mut dyn KvWrite,
        _to: &[u8],
        coins: &[Coin],
    ) -> Result<()> {
        Self::check_send_enabled(store, coins)
    }

    fn check_deployer(
        &self,
        _: &BlockCtx,
        _: &mut dyn KvWrite,
        _: &[u8],
    ) -> Result<()> {
        Ok(())
    }

    fn execute(
        &self,
        _: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        sender: &[u8],
        msg: &AnyMsg,
    ) -> Result<ExecResult> {
        if msg.type_url != "/cosmos.bank.v1beta1.MsgSend" {
            return Err(wasm::INVALID_MSG.wrap(format!(
                "Cannot unpack proto message with type URL: {}",
                msg.type_url
            )));
        }
        let msg = MsgSend::decode(msg.value.as_slice()).unwrap();
        let address = |text: &str| {
            decode_address(text).map_err(|e| sdk::INVALID_ADDRESS.wrap(e))
        };
        let (from, to) =
            (address(&msg.from_address)?, address(&msg.to_address)?);
        let coins: Vec<Coin> = msg
            .amount
            .iter()
            .map(|c| Coin {
                denom: c.denom.clone(),
                amount: U256::from_str_radix(&c.amount, 10).unwrap(),
            })
            .collect();
        if coins.is_empty() || validate_coins(&coins).is_err() {
            let coins = nibiru_node_fees::coins_to_string(&coins);
            return Err(sdk::INVALID_COINS.wrap(coins));
        }
        if from != sender {
            return Err(
                sdk::UNAUTHORIZED.wrap("contract doesn't have permission")
            );
        }
        let mut store = GasKv::new(store, gas);
        Self::check_send_enabled(&mut store, &coins)?;
        let events = NativeBank.send(&mut store, &from, &to, &coins)?;
        Ok(ExecResult {
            events,
            ..Default::default()
        })
    }

    fn query(
        &self,
        _: &Ctx,
        store: &mut dyn KvWrite,
        gas: &mut dyn GasMeter,
        query: &ChainQuery,
    ) -> Result<Vec<u8>> {
        let store = GasKv::new(store, gas);
        let coin = |denom: &str, amount: String| wire::Coin {
            denom: denom.into(),
            amount,
        };
        match query {
            ChainQuery::Bank(BankQuery::Balance { address, denom }) => {
                let address = decode_address(address)
                    .map_err(|_| sdk::INVALID_ADDRESS.wrap(address.clone()))?;
                let amount =
                    NativeBank.balance(&store, &address, denom)?.to_string();
                // Go fails after the read, so its gas counts.
                if nibiru_node_fees::validate_denom(denom).is_err() {
                    return Err(Error::Panic("invalid denom".into()));
                }
                let amount = BTreeMap::from([("amount", coin(denom, amount))]);
                Ok(wire::to_json(&amount))
            }
            ChainQuery::Bank(BankQuery::AllBalances { address }) => {
                let address = decode_address(address)
                    .map_err(|_| sdk::INVALID_ADDRESS.wrap(address.clone()))?;
                let prefix =
                    [&[2, address.len() as u8], address.as_slice()].concat();
                let start = store_key("bank", &prefix);
                let end = crate::keys::prefix_end(&start);
                let mut coins = vec![];
                for row in store.range(Some(&start), Some(&end), false)? {
                    let (key, value) = row?;
                    let text = |bytes: &[u8]| {
                        String::from_utf8(bytes.to_vec()).unwrap()
                    };
                    coins.push(coin(&text(&key[start.len()..]), text(&value)));
                }
                Ok(wire::to_json(&BTreeMap::from([("amount", coins)])))
            }
            ChainQuery::Stargate { path, .. } => {
                let kind =
                    format!("'{path}' path is not allowed from the contract");
                Err(Error::undefined("")
                    .with_system(SystemError::UnsupportedRequest { kind }))
            }
            ChainQuery::Custom { role, .. } => {
                let kind = match role.as_str() {
                    "" => "custom".into(),
                    role => format!("custom query for {role}"),
                };
                Err(Error::undefined(kind.clone())
                    .with_system(SystemError::UnsupportedRequest { kind }))
            }
            _ => unimplemented!("no vector uses {query:?}"),
        }
    }

    fn on_instantiate(
        &self,
        _: &Ctx,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        _: &[u8],
    ) -> Result<Vec<Event>> {
        Ok(vec![])
    }

    fn role_message(
        &self,
        ctx: &Ctx,
        store: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        msg: &RawValue,
    ) -> Result<()> {
        assert_eq!(ctx.callback_sender(), Some(&[1; 20][..]));
        store.set(&store_key("role", role.as_bytes()), msg.get().as_bytes())?;
        events.push(Event {
            kind: role.into(),
            attributes: vec![],
        });
        Ok(())
    }

    fn role_effect(
        &self,
        _: &Ctx,
        caller: RoleCaller,
        _: &mut dyn KvWrite,
        _: &mut dyn GasMeter,
        events: &mut Vec<Event>,
        role: &str,
        _: &RawValue,
    ) -> Result<()> {
        events.push(Event {
            kind: format!("{role} effect"),
            attributes: caller
                .signer
                .map(|signer| ("signer".into(), encode_address(signer)))
                .into_iter()
                .collect(),
        });
        Ok(())
    }
}

fn new_host(authority: &str) -> (WasmHost, tempfile::TempDir) {
    let dir = tempfile::tempdir().unwrap();
    let config = Config {
        dir: dir.path().into(),
        memory_cache_mib: 100,
        authority: authority.into(),
    };
    (WasmHost::new(config, Arc::new(TestChain)).unwrap(), dir)
}

fn repo_file(path: &str) -> Vec<u8> {
    let root = Path::new(env!("CARGO_MANIFEST_DIR")).join("../../..");
    std::fs::read(root.join(path)).expect(path)
}

fn text(records: &Batch) -> Vec<String> {
    let show = |bytes: &[u8]| bytes.escape_ascii().to_string();
    records
        .iter()
        .map(|(k, v)| format!("{} = {:?}", show(k), v.as_deref().map(show)))
        .collect()
}

#[test]
fn repeats_chosen_calls() {
    replay(
        &Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata/vectors.jsonl"),
    );
}

#[test]
fn echo_contract_is_built_from_its_source() {
    let dir = Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata");
    let built = wat::parse_file(dir.join("echo.wat")).unwrap();
    assert!(std::fs::read(dir.join("echo.wasm")).unwrap() == built);
}

#[test]
fn repeats_random_calls() {
    replay(&Path::new(env!("CARGO_MANIFEST_DIR")).join("testdata/random.jsonl"));
}

/// Replays recordings too large to check in: `gen -seed 7 -count 1000`.
#[test]
#[ignore = "needs WASM_VECTORS, a directory of recordings"]
fn repeats_recordings() {
    let dir = std::env::var("WASM_VECTORS").unwrap();
    let mut paths: Vec<_> = std::fs::read_dir(dir)
        .unwrap()
        .map(|f| f.unwrap().path())
        .filter(|path| path.extension().is_some_and(|e| e == "jsonl"))
        .collect();
    paths.sort();
    assert!(!paths.is_empty());
    let failed: Vec<_> = paths
        .iter()
        .filter(|path| std::panic::catch_unwind(|| replay(path)).is_err())
        .collect();
    assert!(failed.is_empty(), "{failed:?}");
}

/// The errors whose text is not Go's yet. A contract can read such text through
/// the EVM's Wasm precompile.
fn known_text_difference(go: &str) -> Option<&'static str> {
    [
        ("code verification info", "source reference"),
        ("json: ", "contract JSON"),
        ("illegal base64", "contract JSON"),
        ("invalid reply_on", "contract JSON"),
        ("invalid vote option", "contract JSON"),
    ]
    .iter()
    .find(|(text, _)| go.contains(text))
    .map(|(_, kind)| *kind)
}

fn replay(path: &Path) {
    let vectors = std::fs::read_to_string(path).unwrap();
    let mut lines = vectors.lines();
    let header: Header = serde_json::from_str(lines.next().unwrap()).unwrap();
    let mut store = MemStore::default();
    for record in header.records {
        store
            .set(
                &store_key(&record.store, &record.key),
                &record.value.unwrap(),
            )
            .unwrap();
    }
    let (host, _dir) = new_host(&header.authority);

    let mut problems = vec![];
    let mut texts = BTreeMap::<&str, usize>::new();
    let mut count = 0;
    for line in lines {
        let step: Step = serde_json::from_str(line).unwrap();
        count += 1;
        let block = BlockCtx {
            chain_id: header.chain_id.clone(),
            height: step.height,
            time_unix_nanos: step.time,
            ..Default::default()
        };
        let ctx = Ctx {
            tx_index: step.tx_index,
            block_gas: step.block_gas,
            ..Ctx::new(&block)
        };
        let mut gas = TxGas::finite(step.gas_limit);
        let mut events = vec![];
        let mut branch = Overlay::new(&store as &dyn KvRead);
        let state = &mut State {
            store: &mut branch,
            gas: &mut gas,
            events: &mut events,
        };
        let address = decode_address(&step.signer).unwrap();
        let result = match step.kind.as_str() {
            "sudo" => host
                .sudo(&ctx, state, &address, &step.value)
                .map(Option::unwrap_or_default),
            "encode" => gojson::from_slice(&step.value)
                .map_err(Error::undefined)
                .and_then(|msg| crate::dispatch::encode(&address, msg))
                .map(|msg| match msg {
                    Some(AnyMsg { type_url, value }) => {
                        [type_url.as_bytes(), b"\n", &value].concat()
                    }
                    None => vec![],
                }),
            "query" => host.query_smart(&ctx, state, &address, &step.value),
            _ => {
                let mut value = step.value.to_vec();
                if !step.code_file.is_empty() {
                    let mut msg =
                        MsgStoreCode::decode(value.as_slice()).unwrap();
                    msg.wasm_byte_code = repo_file(&step.code_file);
                    value = msg.encode_to_vec();
                }
                let msg = AnyMsg {
                    type_url: step.type_url.clone(),
                    value,
                };
                // Vectors also fund accounts with bank messages.
                host.run_any(&ctx, state, &address, &msg)
            }
        };
        let mut batch = branch.into_batch();

        let before = problems.len();
        let mut differ = |what: &str, got: String, want: String| {
            if got != want {
                problems.push(format!(
                    "{}: {what}\n  got  {got}\n  want {want}",
                    step.name
                ));
            }
        };
        let (codespace, code) = match &result {
            Ok(_) => (String::new(), 0),
            Err(Error::Abci {
                codespace, code, ..
            }) => (codespace.clone(), *code),
            Err(Error::OutOfGas) => ("sdk".into(), 11),
            Err(Error::Panic(_)) => ("undefined".into(), 111222),
            Err(error) => panic!("{}: {error}", step.name),
        };
        let failure = result
            .as_ref()
            .err()
            .map(Error::to_string)
            .unwrap_or_default();
        differ(
            "code",
            format!("{codespace}/{code}"),
            format!("{}/{}", step.codespace, step.code),
        );
        if failure != step.log {
            match known_text_difference(&step.log) {
                Some(kind) => *texts.entry(kind).or_default() += 1,
                None => differ("log", failure, step.log.clone()),
            }
        }
        differ("gas", gas.used().to_string(), step.gas_used.to_string());
        if let Ok(data) = &result {
            let want = step.data.as_deref().unwrap_or_default();
            differ(
                "data",
                data.escape_ascii().to_string(),
                want.escape_ascii().to_string(),
            );
            let want: Vec<Event> = step
                .events
                .into_iter()
                .map(|e| Event {
                    kind: e.kind,
                    attributes: e.attributes,
                })
                .collect();
            let got = if step.kind == "query" { vec![] } else { events };
            differ("events", format!("{got:#?}"), format!("{want:#?}"));
        } else {
            batch.clear();
        }
        // Go's diff leaves out writes that change nothing.
        batch.retain(|key, value| store.get(key).unwrap() != *value);
        let want: Batch = step
            .writes
            .into_iter()
            .map(|r| (store_key(&r.store, &r.key), r.value.map(Into::into)))
            .collect();
        differ(
            "records",
            format!("{:#?}", text(&batch)),
            format!("{:#?}", text(&want)),
        );
        // Such a call must differ, so that it is not forgotten when it no
        // longer does. It leaves no other trace here.
        if step.name.starts_with("expected difference: ") {
            assert!(problems.len() > before, "{} is equal now", step.name);
            problems.truncate(before);
        }
        // Go's records keep one difference from hiding in later calls.
        apply(want, &mut store).unwrap();
    }
    println!(
        "{}: {count} calls, error text differs: {texts:?}",
        path.display()
    );
    assert!(count > 100, "only {count} calls recorded");
    assert!(
        problems.is_empty(),
        "{}: {} differences in {count} calls:\n{}",
        path.display(),
        problems.len(),
        problems.join("\n")
    );
}

/// Anyone may store and instantiate code.
fn open_params() -> crate::proto::Params {
    let everybody = AccessType::Everybody as i32;
    crate::proto::Params {
        code_upload_access: AccessConfig {
            permission: everybody,
            addresses: vec![],
        },
        instantiate_default_permission: everybody,
    }
}

/// A role's callback commits its writes and native events together, and only
/// the registered contract may send native operations.
#[test]
fn role_callbacks_commit_or_leave_no_trace() {
    let alice = [1; 20];
    let (host, _dir) = new_host("");
    let block = BlockCtx {
        chain_id: "test".into(),
        height: 1,
        time_unix_nanos: 1,
        ..Default::default()
    };
    let ctx = Ctx::new(&block);
    let mut store = MemStore::default();
    store
        .set(&crate::keys::params(), &open_params().encode_to_vec())
        .unwrap();
    let mut gas = TxGas::finite(u64::MAX);
    let sender = encode_address(&alice);
    let mut run = |name: &str, value: Vec<u8>| {
        let type_url = format!("/cosmwasm.wasm.v1.{name}");
        let msg = AnyMsg { type_url, value };
        let sender = encode_address(&alice);
        Module::execute(&host, &block, &mut store, &mut gas, &sender, &msg)
            .unwrap()
    };
    let code = MsgStoreCode {
        sender: sender.clone().into(),
        wasm_byte_code: repo_file("x/wasm/testdata/reflect.wasm"),
        instantiate_permission: None,
    };
    run("MsgStoreCode", code.encode_to_vec());
    let init = MsgInstantiateContract {
        sender: sender.into(),
        code_id: 1,
        label: "x".into(),
        msg: b"{}".to_vec(),
        ..Default::default()
    };
    run("MsgInstantiateContract", init.encode_to_vec());
    let contract = crate::keys::classic_address(1, 1);
    let native = br#"{"reflect_msg":{"msgs":[{"custom":{"debug":"x"}}]}}"#;

    let mut call = |role: &str, limit| {
        host.execute_callback(&ctx, &mut store, role, &alice, native, limit)
    };
    assert!(
        call("mint", 1_000_000).1.is_err(),
        "no contract has the role"
    );
    store
        .set(&crate::keys::x_contract("mint"), &contract)
        .unwrap();
    let before = store.0.clone();
    let mut call = |limit| {
        host.execute_callback(&ctx, &mut store, "mint", &alice, native, limit)
    };
    let (used, result) = call(66_000);
    assert_eq!(used, 66_000);
    assert!(result
        .unwrap_err()
        .to_string()
        .contains("exceeded gas limit"));
    let (used, result) = call(1_000_000);
    assert_eq!(result.unwrap()[0].kind, "mint");
    assert!(used < 1_000_000);
    let written = store_key("role", b"mint");
    assert_eq!(store.get(&written).unwrap().unwrap(), br#"{"debug":"x"}"#);
    store.0.remove(&written);
    assert_eq!(store.0, before);

    // Outside a callback the same message is unknown.
    let state = &mut State {
        store: &mut Overlay::new(&store as &dyn KvRead),
        gas: &mut gas,
        events: &mut vec![],
    };
    let error = host
        .execute(&ctx, state, &contract, &alice, native, &[])
        .unwrap_err();
    assert_eq!(error.redacted().unwrap(), "codespace: wasm, code: 20");

    // With a role it is an effect, whose events a role call keeps apart.
    store.set(&crate::keys::x_role(&contract), b"mint").unwrap();
    let mut events = vec![];
    let state = &mut State {
        store: &mut Overlay::new(&store as &dyn KvRead),
        gas: &mut gas,
        events: &mut events,
    };
    host.execute(&ctx, state, &contract, &alice, native, &[])
        .unwrap();
    let is_effect = |event: &Event| event.kind == "mint effect";
    let own = state.events.iter().find(|event| is_effect(event)).unwrap();
    assert!(own.attributes.is_empty(), "no signer was checked");
    state.events.clear();
    let (_, native_events) = host
        .call_role(&ctx, state, &contract, Some(&alice), native)
        .unwrap();
    assert!(!state.events.iter().any(is_effect));
    assert!(native_events.len() == 1 && is_effect(&native_events[0]));
    let signer = ("signer".to_string(), encode_address(&alice));
    assert_eq!(native_events[0].attributes, [signer]);
}

/// Go accepts a signer only for the contract that was called with it.
#[test]
fn a_called_contract_does_not_inherit_the_signer() {
    let alice = [1; 20];
    let (host, _dir) = new_host("");
    let block = BlockCtx {
        chain_id: "test".into(),
        height: 1,
        time_unix_nanos: 1,
        ..Default::default()
    };
    let ctx = Ctx::new(&block);
    let mut store = MemStore::default();
    store
        .set(&crate::keys::params(), &open_params().encode_to_vec())
        .unwrap();
    let mut gas = TxGas::finite(u64::MAX);
    let sender = encode_address(&alice);
    let a = crate::keys::classic_address(1, 1);
    let b = crate::keys::classic_address(1, 2);
    let mut run = |name: &str, value: Vec<u8>| {
        let type_url = format!("/cosmwasm.wasm.v1.{name}");
        let msg = AnyMsg { type_url, value };
        Module::execute(&host, &block, &mut store, &mut gas, &sender, &msg)
            .unwrap();
    };
    let code = MsgStoreCode {
        sender: sender.clone().into(),
        wasm_byte_code: repo_file("x/wasm/testdata/reflect.wasm"),
        instantiate_permission: None,
    };
    run("MsgStoreCode", code.encode_to_vec());
    for label in ["a", "b"] {
        let init = MsgInstantiateContract {
            sender: sender.clone().into(),
            code_id: 1,
            label: label.into(),
            msg: b"{}".to_vec(),
            ..Default::default()
        };
        run("MsgInstantiateContract", init.encode_to_vec());
    }
    store.set(&crate::keys::x_role(&a), b"a").unwrap();
    store.set(&crate::keys::x_role(&b), b"b").unwrap();

    let state = &mut State {
        store: &mut Overlay::new(&store as &dyn KvRead),
        gas: &mut gas,
        events: &mut vec![],
    };
    // Only its owner may use a reflect contract, so B gets A for one.
    let owner =
        format!(r#"{{"change_owner":{{"owner":"{}"}}}}"#, encode_address(&a));
    host.execute(&ctx, state, &b, &alice, owner.as_bytes(), &[])
        .unwrap();
    let native = r#"{"custom":{"debug":"x"}}"#;
    let for_b = Binary::from(
        format!(r#"{{"reflect_msg":{{"msgs":[{native}]}}}}"#).into_bytes(),
    );
    let msg = format!(
        r#"{{"reflect_msg":{{"msgs":[{native},{{"wasm":{{"execute":{{"contract_addr":"{}","msg":"{}","funds":[]}}}}}}]}}}}"#,
        encode_address(&b),
        for_b.to_base64(),
    );
    let (_, own) = host
        .call_role(&ctx, state, &a, Some(&alice), msg.as_bytes())
        .unwrap();
    let signer = ("signer".to_string(), encode_address(&alice));
    assert_eq!(own.len(), 1);
    assert_eq!(
        (&own[0].kind[..], &own[0].attributes[..]),
        ("a effect", &[signer][..])
    );
    let called: Vec<_> = state
        .events
        .iter()
        .filter(|e| e.kind == "b effect")
        .collect();
    assert_eq!(called.len(), 1);
    assert!(called[0].attributes.is_empty(), "{:?}", called[0]);

    // A message of the transaction has its sender as the signer of A's call.
    // What A starts has none, also when A sends such a message.
    state.events.clear();
    let execute = MsgExecuteContract {
        sender: sender.clone().into(),
        contract: encode_address(&a).into(),
        msg: msg.into_bytes(),
        ..Default::default()
    };
    let execute = AnyMsg {
        type_url: "/cosmwasm.wasm.v1.MsgExecuteContract".into(),
        value: execute.encode_to_vec(),
    };
    host.run_message_as(&ctx, state, &alice, &execute).unwrap();
    let signers = |kind: &str| -> Vec<_> {
        let events = state.events.iter().filter(|e| e.kind == kind);
        events.map(|e| e.attributes.clone()).collect()
    };
    let signer = ("signer".to_string(), encode_address(&alice));
    assert_eq!(signers("a effect"), [vec![signer]]);
    let unsigned: Vec<(String, String)> = vec![];
    assert_eq!(signers("b effect"), [unsigned]);
}

#[test]
fn code_of_up_to_3_mib_is_stored() {
    let (host, _dir) = new_host("");
    let block = BlockCtx {
        chain_id: "test".into(),
        height: 1,
        time_unix_nanos: 1,
        ..Default::default()
    };
    let echo = include_str!("../testdata/echo.wat");
    let echo = wat::parse_str(echo).unwrap();
    // The bytes that a custom section adds: its ID, its length in four bytes,
    // an empty name and the padding.
    let padded = |size: usize| {
        let rest = size - echo.len() - 5;
        let length = [0, 7, 14, 21].map(|shift| {
            let more = if shift < 21 { 0x80 } else { 0 };
            (rest >> shift) as u8 & 0x7f | more
        });
        [&echo[..], &[0], &length, &vec![0; rest]].concat()
    };
    let mut store = MemStore::default();
    store
        .set(&crate::keys::params(), &open_params().encode_to_vec())
        .unwrap();
    let mut upload = |size: usize| {
        let sender = encode_address(&[1; 20]);
        let code = MsgStoreCode {
            sender: sender.clone().into(),
            wasm_byte_code: padded(size),
            instantiate_permission: None,
        };
        assert_eq!(code.wasm_byte_code.len(), size);
        let msg = AnyMsg {
            type_url: "/cosmwasm.wasm.v1.MsgStoreCode".into(),
            value: code.encode_to_vec(),
        };
        let gas = &mut TxGas::finite(u64::MAX);
        Module::execute(&host, &block, &mut store, gas, &sender, &msg)
    };
    upload(800 * 1024 + 1).unwrap();
    upload(3 * 1024 * 1024).unwrap();
    let error = upload(3 * 1024 * 1024 + 1).unwrap_err().to_string();
    assert!(error.contains("longer than 3145728 bytes"), "{error}");
}

/// A contract that aborts fails in the ordinary way, and so does one whose
/// call panics in the host. A code file that is missing or damaged is a fault
/// of this node, also when another contract made the call.
#[test]
fn faults_of_the_node_are_not_contract_failures() {
    let (host, dir) = new_host("");
    let echo = include_str!("../testdata/echo.wat").trim_end();
    let aborts = r#"(func (export "migrate") (param i32 i32) (result i32)
        unreachable))"#;
    let source = [echo.strip_suffix(')').unwrap(), aborts].concat();
    let wasm = wat::parse_str(source).unwrap();
    let good = host.restore_code(&wasm).unwrap();
    let (missing, damaged) = ([1; 32], [2; 32]);
    let file = format!("state/wasm/{}.wasm", hex::encode(damaged));
    std::fs::write(dir.path().join(file), "damaged").unwrap();
    assert_eq!(host.code(&good).unwrap(), wasm);
    for bad in [&missing[..], &damaged, b"short"] {
        assert!(matches!(host.code(bad), Err(Error::Store(_))));
    }

    // A contract whose code file is damaged, for the nested call.
    let callee = [7; 32];
    let mut store = MemStore::default();
    let code = CodeInfo {
        code_hash: damaged.to_vec(),
        ..Default::default()
    };
    store
        .set(&crate::keys::code(1), &code.encode_to_vec())
        .unwrap();
    let info = ContractInfo {
        code_id: 1,
        ..Default::default()
    };
    store
        .set(&crate::keys::contract(&callee), &info.encode_to_vec())
        .unwrap();

    let block = BlockCtx {
        height: 1,
        time_unix_nanos: 1,
        ..Default::default()
    };
    let call = |checksum: &[u8], entry, msg: &[u8]| {
        let mut gas = TxGas::finite(10_000_000);
        let state = &mut State {
            store: &mut Overlay::new(&store as &dyn KvRead),
            gas: &mut gas,
            events: &mut vec![],
        };
        let ctx = Ctx::new(&block);
        let result = host
            .call::<gojson::Bytes>(&ctx, state, &[3; 32], checksum, entry, msg);
        (result.map(|answer| answer.map(|_| ())), gas.used())
    };

    let (result, _) = call(&good, Entry::Migrate, b"{}");
    let text = result.unwrap().unwrap_err();
    assert!(
        text.starts_with("Error calling the VM: Error executing Wasm: "),
        "{text}"
    );

    let query = |json: String| format!("\"{}\"", hex::encode(json));
    let nested = query(format!(
        r#"{{"wasm":{{"smart":{{"contract_addr":"{}","msg":"e30="}}}}}}"#,
        encode_address(&callee)
    ));
    // `TestChain` panics on staking queries. As in Go, the contract fails.
    let panics = query(r#"{"staking":{"bonded_denom":{}}}"#.into());
    let (result, used) = call(&good, Entry::Sudo, panics.as_bytes());
    assert_eq!(result.unwrap().unwrap_err(), "Caught panic");
    assert_eq!(used, 0);

    for (checksum, entry, msg, fault) in [
        (
            &missing[..],
            Entry::Migrate,
            "{}",
            "Error opening Wasm file",
        ),
        (&damaged[..], Entry::Migrate, "{}", "Hash doesn't match"),
        (
            &good[..],
            Entry::Sudo,
            nested.as_str(),
            "Hash doesn't match",
        ),
    ] {
        let error = call(checksum, entry, msg.as_bytes()).0.unwrap_err();
        assert!(
            matches!(&error, Error::Store(text) if text.contains(fault)),
            "{error:?}"
        );
    }
}

/// A refused custom part refuses the whole message, so its burn does not run.
/// This follows `XHost` in x/wasm/keeper/x_contract_grants.go. In a node without
/// it the burn still runs, so the recorded calls leave this case out.
#[test]
fn a_custom_part_decides_the_whole_message() {
    let (host, _dir) = new_host("");
    let block = BlockCtx::default();
    let contract = [3; 32];
    let mut store = MemStore::default();
    let coin = |amount: u64| Coin::new("uusd", U256::from(amount));
    NativeBank.mint(&mut store, &contract, &[coin(5)]).unwrap();
    let left = |json: &str| {
        let mut branch = Overlay::new(&store as &dyn KvRead);
        let state = &mut State {
            store: &mut branch,
            gas: &mut TxGas::finite(1_000_000),
            events: &mut vec![],
        };
        let msg = gojson::from_slice(json.as_bytes()).unwrap();
        let result = host.dispatch(&Ctx::new(&block), state, &contract, msg);
        let left = NativeBank.balance(&branch, &contract, "uusd").unwrap();
        (result.map_err(|e| e.redacted().unwrap()), left)
    };
    let burn = r#""bank":{"burn":{"amount":[{"denom":"uusd","amount":"2"}]}}"#;
    let unknown = Err("codespace: wasm, code: 20".to_string());
    for custom in ["{}", "null"] {
        let both = left(&format!(r#"{{"custom":{custom},{burn}}}"#));
        assert_eq!(both, (unknown.clone(), U256::from(5)));
    }
    assert_eq!(left(&format!("{{{burn}}}")), (Ok(vec![]), U256::from(3)));
}
