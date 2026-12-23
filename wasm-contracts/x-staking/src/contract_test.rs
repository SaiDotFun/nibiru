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
use crate::error::ContractError;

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

fn ask<T: serde::de::DeserializeOwned>(deps: &TestDeps, msg: Value) -> T {
    let msg = from_json(msg.to_string()).unwrap();
    from_json(query(deps.as_ref(), mock_env(), msg).unwrap()).unwrap()
}

/// What an effect adds to the bonded pool.
fn bonded_change(effect: &Value) -> i128 {
    let (name, fields) = effect.as_object().unwrap().iter().next().unwrap();
    let bonded = |key: &str| fields[key] == "bonded_tokens_pool";
    let amount = || -> i128 {
        fields["amount"]["amount"].as_str().unwrap().parse().unwrap()
    };
    match name.as_str() {
        "delegate_coins" if bonded("pool") => amount(),
        "move_pool" if bonded("to") => amount(),
        "move_pool" => -amount(),
        "burn" if bonded("pool") => -amount(),
        _ => 0,
    }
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
    let mut bonded_pool = 0i128;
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
                // The tally reads the pool from the validators, not the bank.
                bonded_pool +=
                    step.effects.iter().map(bonded_change).sum::<i128>();
                let tally: TallyValidators =
                    ask(&deps, json!({"tally_validators": {}}));
                assert_eq!(
                    tally.bonded_tokens.u128() as i128,
                    bonded_pool,
                    "{at}"
                );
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
            json!({"pubkey": Binary::from(key.to_vec()), "power": update.power})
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

/// Undelegates and redelegates through the contract, then lets both finish.
#[test]
fn stake_leaves_by_undelegating_and_redelegating() {
    let mut deps = deps_with(&Store::new(), "");
    let mut env = mock_env();
    env.block.height = 10;
    let operators = [AccAddr(vec![1; 20]), AccAddr(vec![2; 20])];
    let [a, b] = operators.clone().map(|account| ValAddr(account.0));
    let user = AccAddr(vec![3; 32]).to_string();
    let unibi = |amount| nibiru_std::cw::Coin::new(amount, "unibi");
    let params = types::Params {
        unbonding_time: 1_000_000_000u64.into(),
        max_validators: 5,
        max_entries: 2,
        historical_entries: 0,
        bond_denom: "unibi".to_string(),
        min_commission_rate: nibiru_std::legacy_dec::LegacyDec::ZERO,
    };
    let info = mock_info(&user, &[]);
    instantiate(
        deps.as_mut(),
        env.clone(),
        info.clone(),
        InstantiateMsg { params },
    )
    .unwrap();
    for (i, operator) in operators.iter().enumerate() {
        let msg = from_json(
            json!({"create_validator": {
                "description": {"moniker": "v", "identity": "", "website": "",
                    "security_contact": "", "details": ""},
                "commission": {"rate": "0", "max_rate": "0", "max_change_rate": "0"},
                "min_self_delegation": "1",
                "pubkey": Binary::from([i as u8; 32]),
                "value": unibi(10_000_000),
            }})
            .to_string(),
        )
        .unwrap();
        let info = mock_info(&operator.to_string(), &[]);
        execute(deps.as_mut(), env.clone(), info, msg).unwrap();
    }
    let mut run = |env: &Env, msg| {
        execute(deps.as_mut(), env.clone(), info.clone(), msg)
    };
    run(&env, ExecuteMsg::Delegate {
        validator: a.clone(),
        amount: unibi(5_000_000),
    })
    .unwrap();
    sudo(deps.as_mut(), env.clone(), SudoMsg::EndBlock {}).unwrap();

    let mut run = |env: &Env, msg| {
        execute(deps.as_mut(), env.clone(), info.clone(), msg)
    };
    let redelegate = |src: &ValAddr, dst: &ValAddr| ExecuteMsg::BeginRedelegate {
        validator_src: src.clone(),
        validator_dst: dst.clone(),
        amount: unibi(1_000_000),
    };
    let undelegate = ExecuteMsg::Undelegate {
        validator: a.clone(),
        amount: unibi(1_000_000),
    };
    for _ in 0..2 {
        run(&env, redelegate(&a, &b)).unwrap();
    }
    assert_eq!(
        run(&env, redelegate(&a, &b)).unwrap_err(),
        ContractError::MaxRedelegationEntries
    );
    assert_eq!(
        run(&env, redelegate(&b, &a)).unwrap_err(),
        ContractError::TransitiveRedelegation
    );
    assert_eq!(
        run(&env, redelegate(&a, &a)).unwrap_err(),
        ContractError::SelfRedelegation
    );
    run(&env, undelegate).unwrap();

    env.block.height += 1;
    env.block.time = env.block.time.plus_seconds(1);
    let response = sudo(deps.as_mut(), env.clone(), SudoMsg::EndBlock {}).unwrap();
    let kinds: Vec<String> = effects(&response)
        .iter()
        .map(|effect| effect["event"]["type"].as_str().unwrap_or("coins").into())
        .collect();
    assert!(kinds.contains(&"complete_unbonding".to_string()), "{kinds:?}");
    assert!(kinds.contains(&"complete_redelegation".to_string()), "{kinds:?}");

    let user: AccAddr = user.parse().unwrap();
    let held = |validator| {
        state::delegation(&deps.storage, &user, validator)
            .unwrap()
            .unwrap()
            .shares
            .to_string()
    };
    assert_eq!(held(&a), "2000000.000000000000000000");
    assert_eq!(held(&b), "2000000.000000000000000000");

    // The same stake, as other contracts see it.
    let both = json!([
        [a, "2000000.000000000000000000"],
        [b, "2000000.000000000000000000"],
    ]);
    let nobody = AccAddr(vec![4; 20]);
    let tally: Value =
        ask(&deps, json!({"tally_delegations": {"delegators": [user, nobody]}}));
    assert_eq!(tally, json!({"delegations": [both, []]}));
    let page = |start_after: Option<&ValAddr>, limit| -> Vec<ValAddr> {
        let found: Vec<types::Delegation> = ask(&deps, json!({
            "delegator_delegations": {
                "delegator": user, "start_after": start_after, "limit": limit,
            }
        }));
        found.into_iter().map(|d| d.validator).collect()
    };
    assert_eq!(page(None, 1), std::slice::from_ref(&a));
    assert_eq!(page(Some(&a), 5), std::slice::from_ref(&b));
    assert!(page(Some(&b), 5).is_empty());
    let tally: TallyValidators = ask(&deps, json!({"tally_validators": {}}));
    let ranked: Vec<_> = tally.validators.iter().map(|v| &v.operator).collect();
    assert_eq!(ranked, [&a, &b]);

    let known = types::cons_addr(&[0; 32]);
    let unknown = ConsAddr(vec![9; 20]);
    let found: Vec<Option<Validator>> = ask(&deps, json!({
        "validators_by_cons_addr": {"cons_addrs": [unknown, known]}
    }));
    assert!(found[0].is_none());
    assert_eq!(found[1].as_ref().unwrap().operator, a);
    let statuses: Vec<ConsensusStatus> = ask(&deps, json!({
        "consensus_status": {
            "addresses": [Binary::from(unknown.0), Binary::from(known.0.clone())]
        }
    }));
    assert_eq!(statuses[0], ConsensusStatus::default());
    assert!(statuses[1].found && !statuses[1].jailed && !statuses[1].unbonded);
    let info: Option<UnjailInfo> =
        ask(&deps, json!({"unjail_info": {"operator": a.account()}}));
    let info = info.unwrap();
    assert_eq!(info.consensus_address, Binary::from(known.0));
    assert_eq!(info.self_delegation.unwrap().u128(), 10_000_000);
    let info: Option<UnjailInfo> =
        ask(&deps, json!({"unjail_info": {"operator": nobody}}));
    assert!(info.is_none());

    // Nothing is left of either operation.
    for prefix in [0x32, 0x33, 0x34, 0x35, 0x36, 0x41, 0x42] {
        assert_eq!(state::scan(&deps.storage, &[prefix]).count(), 0, "{prefix:x}");
    }
}
