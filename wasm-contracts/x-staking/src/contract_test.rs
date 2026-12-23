use std::collections::BTreeMap;

use nibiru_std::cw::testing::{
    mock_env, mock_info, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    from_json, ContractResult as QueryResult, OwnedDeps, SystemResult, Timestamp,
};
use nibiru_std::proto::cosmos::staking::v1beta1::ValidatorUpdates;
use nibiru_std::proto::tendermint::crypto::public_key::Sum;
use serde::Deserialize;
use serde_json::{json, Value};

use super::*;

/// One call to the Go module, recorded by `parity/trace_test.go`.
#[derive(Deserialize)]
struct Step {
    height: u64,
    time: String,
    execute: Option<Value>,
    sudo: Option<Value>,
    #[serde(default)]
    sender: String,
    #[serde(default)]
    error: String,
    #[serde(default)]
    data: Value,
    #[serde(default)]
    effects: Vec<Value>,
    #[serde(default)]
    store: BTreeMap<String, Option<Binary>>,
}

type Store = BTreeMap<Vec<u8>, Vec<u8>>;
type TestDeps = OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery>;

fn slashing() -> String {
    // The Go recorder calls from the slashing module account.
    "nibi1slashing".to_string()
}

fn deps_with(store: &Store, slashing: &str) -> TestDeps {
    let mut storage = MockStorage::default();
    for (key, value) in store {
        storage.set(key, value);
    }
    let slashing = slashing.to_string();
    OwnedDeps {
        storage,
        api: MockApi::default(),
        querier: MockQuerier::new(&[]).with_custom_handler(move |query| {
            let HostQuery::XContract { role } = query;
            let found = (role == SLASHING_ROLE).then_some(&slashing);
            SystemResult::Ok(QueryResult::Ok(to_json_binary(&found).unwrap()))
        }),
        custom_query_type: Default::default(),
    }
}

fn dump(storage: &dyn Storage) -> Store {
    storage.range(None, None, Order::Ascending).collect()
}

fn effects(response: &Response<HostMsg>) -> Vec<Value> {
    match response.messages.as_slice() {
        [] => vec![],
        [one] => {
            let CosmosMsg::Custom(msg) = &one.msg else {
                panic!("unexpected message {:?}", one.msg)
            };
            msg.staking
                .iter()
                .map(|effect| serde_json::to_value(effect).unwrap())
                .collect()
        }
        many => panic!("{} messages", many.len()),
    }
}

/// The recording gives the codespace and code. Go panics and plain errors
/// have neither.
fn same_error(error: &ContractError, recorded: &str) -> bool {
    let text = error.to_string();
    let has_code = text.starts_with("staking/") || text.starts_with("sdk/");
    if recorded == "other" {
        !has_code
    } else {
        text.starts_with(&format!("{recorded}:"))
    }
}

#[test]
fn replays_the_go_module() {
    let path = std::env::var("STAKING_TRACE")
        .unwrap_or_else(|_| "testdata/trace.jsonl".to_string());
    let trace = std::fs::read_to_string(path).unwrap();
    let mut store = Store::new();
    let mut succeeded = BTreeMap::<String, usize>::new();
    let mut errors = BTreeMap::<String, usize>::new();
    for (index, line) in trace.lines().enumerate() {
        let step: Step = serde_json::from_str(line).unwrap();
        let is_slashing = step
            .execute
            .as_ref()
            .is_some_and(|m| m.get("slash").or(m.get("unjail")).is_some());
        let registered = if is_slashing {
            step.sender.clone()
        } else {
            slashing()
        };
        let mut deps = deps_with(&store, &registered);
        if index == 0 {
            // Later calls need params, and this first call replaces them.
            let msg = step.sudo.as_ref().unwrap()["update_params"].clone();
            let params = serde_json::from_value(msg).unwrap();
            state::set_params(&mut deps.storage, &params);
        }
        let mut env = mock_env();
        env.block.height = step.height;
        env.block.time = Timestamp::from_nanos(step.time.parse().unwrap());

        let (name, result) = if let Some(msg) = step.execute {
            let name = msg.as_object().unwrap().keys().next().unwrap().clone();
            let info = mock_info(&step.sender, &[]);
            let msg = from_json(msg.to_string()).unwrap();
            (name, execute(deps.as_mut(), env, info, msg))
        } else {
            let msg = step.sudo.unwrap_or(json!({"end_block": {}}));
            let name = msg.as_object().unwrap().keys().next().unwrap().clone();
            let msg = from_json(msg.to_string()).unwrap();
            (name, sudo(deps.as_mut(), env, msg))
        };

        let at = format!("step {index}: {line}");
        match result {
            Err(error) => {
                assert!(same_error(&error, &step.error), "{error}\n{at}");
                *errors.entry(step.error).or_default() += 1;
            }
            Ok(response) => {
                assert_eq!(step.error, "", "{at}");
                assert_eq!(effects(&response), step.effects, "{at}");
                let data = match (&response.data, name.as_str()) {
                    (None, _) => Value::Null,
                    (Some(data), "end_block") => updates_json(data),
                    (Some(data), _) => serde_json::from_slice(data).unwrap(),
                };
                assert_eq!(data, step.data, "{at}");
                for (key, value) in step.store {
                    let key = Binary::from_base64(&key).unwrap().to_vec();
                    match value {
                        // Go's empty index values are one byte here.
                        Some(v) if v.is_empty() => store.insert(key, vec![1]),
                        Some(v) => store.insert(key, v.to_vec()),
                        None => store.remove(&key),
                    };
                }
                assert_eq!(dump(&deps.storage), store, "{at}");
                *succeeded.entry(name).or_default() += 1;
            }
        }
    }
    println!("succeeded: {succeeded:?}\nerrors: {errors:?}");
    for name in [
        "create_validator",
        "edit_validator",
        "delegate",
        "undelegate",
        "begin_redelegate",
        "cancel_unbonding_delegation",
        "slash",
        "unjail",
        "end_block",
    ] {
        assert!(succeeded.contains_key(name), "{name} never succeeded");
    }
}

fn updates_json(data: &Binary) -> Value {
    let updates = ValidatorUpdates::decode(data.as_slice()).unwrap().updates;
    updates
        .into_iter()
        .map(|update| {
            let Some(Sum::Ed25519(key)) = update.pub_key.unwrap().sum else {
                panic!("key type")
            };
            json!({"pubkey": Binary::from(key), "power": update.power})
        })
        .collect()
}

#[test]
fn only_slashing_can_slash_and_unjail() {
    let address = Binary::from([1; 20]);
    let sender = AccAddr(vec![9; 20]).to_string();
    let other = AccAddr(vec![8; 20]).to_string();
    let params = types::Params {
        unbonding_time: 1u64.into(),
        max_validators: 1,
        max_entries: 1,
        historical_entries: 0,
        bond_denom: "unibi".to_string(),
        min_commission_rate: nibiru_std::legacy_dec::LegacyDec::ZERO,
    };
    let slash = ExecuteMsg::Slash {
        consensus_address: address.clone(),
        infraction_height: (-1i64).into(),
        power: 1i64.into(),
        fraction: "0.05".parse().unwrap(),
        jail: true,
    };
    let unjail = ExecuteMsg::Unjail {
        consensus_address: address,
    };
    for msg in [slash.clone(), unjail] {
        let mut deps = deps_with(&Store::new(), &other);
        state::set_params(&mut deps.storage, &params);
        let info = mock_info(&sender, &[]);
        let error = execute(deps.as_mut(), mock_env(), info, msg).unwrap_err();
        assert!(error.to_string().contains("only the x/slashing"), "{error}");
    }

    // A validator that is gone burns nothing.
    let mut deps = deps_with(&Store::new(), &sender);
    state::set_params(&mut deps.storage, &params);
    let info = mock_info(&sender, &[]);
    let response = execute(deps.as_mut(), mock_env(), info, slash).unwrap();
    assert_eq!(response.data.unwrap(), Binary::from(b"\"0\""));
    assert!(response.messages.is_empty());
}
