//! Replays what the Go distribution keeper did. See `parity/trace_test.go`.
use nibiru_std::cw::{
    from_json,
    testing::{mock_env, mock_info, MockApi, MockQuerier, MockStorage},
    to_json_vec, Attribute, ContractResult, CosmosMsg, Order, OwnedDeps,
    Storage, SystemResult,
};
use serde::{de::DeserializeOwned, Deserialize};
use serde_json::{json, Value};

use super::*;
use crate::decimal::Coin;
use crate::state::{HISTORICAL, STARTING_INFOS};

pub type Deps =
    OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery>;

/// Deps whose host registers "staking" and blocks one address.
pub fn deps(blocked: String) -> Deps {
    OwnedDeps {
        storage: MockStorage::default(),
        api: MockApi::default(),
        querier: MockQuerier::new(&[]).with_custom_handler(move |query| {
            SystemResult::Ok(ContractResult::Ok(
                match query {
                    HostQuery::XContract { role } => {
                        assert_eq!(role, "x/staking");
                        to_json_binary("staking")
                    }
                    HostQuery::BlockedAddr { address } => {
                        to_json_binary(&(*address == blocked))
                    }
                }
                .unwrap(),
            ))
        }),
        custom_query_type: Default::default(),
    }
}

/// Answers the next staking queries with one JSON value.
pub fn answer(deps: &mut Deps, value: impl serde::Serialize) {
    let binary = to_json_binary(&value).unwrap();
    deps.querier.update_wasm(move |_| {
        SystemResult::Ok(ContractResult::Ok(binary.clone()))
    });
}

#[derive(Deserialize)]
struct Step {
    height: u64,
    entry: String,
    #[serde(default)]
    sender: String,
    msg: Value,
    #[serde(default)]
    staking: Value,
    ok: bool,
    #[serde(default)]
    data: Value,
    #[serde(default)]
    sends: Vec<Send>,
    #[serde(default)]
    events: Vec<TraceEvent>,
    balance: String,
    state: String,
}

#[derive(Deserialize, Debug, PartialEq)]
struct Send {
    to: String,
    amount: Vec<Coin>,
}

#[derive(Deserialize)]
struct TraceEvent {
    r#type: String,
    attrs: Vec<(String, String)>,
}

fn msg<T: DeserializeOwned>(value: &Value) -> T {
    from_json(serde_json::to_vec(value).unwrap()).unwrap()
}

fn copy(storage: &MockStorage) -> MockStorage {
    let mut copy = MockStorage::default();
    for (key, value) in storage.range(None, None, Order::Ascending) {
        copy.set(&key, &value);
    }
    copy
}

/// The same text and FNV-1a hash as the recorder's `hash`.
fn state_hash(storage: &MockStorage) -> String {
    let all = Order::Ascending;
    let account = |bytes: &[u8]| account_string(bytes).unwrap();
    let operator = |bytes: &[u8]| operator_string(bytes).unwrap();
    let mut lines = vec![format!("p {}", COMMUNITY_POOL.load(storage).unwrap())];
    lines.extend(VALIDATORS.range(storage, None, None, all).map(|entry| {
        let (v, r) = entry.unwrap();
        format!(
            "v {} {} {} {} {}",
            operator(&v),
            r.period,
            r.current,
            r.commission,
            r.outstanding
        )
    }));
    lines.extend(HISTORICAL.range(storage, None, None, all).map(|entry| {
        let ((v, period), h) = entry.unwrap();
        format!("h {} {period} {} {}", operator(&v), h.ratio, h.references)
    }));
    lines.extend(STARTING_INFOS.range(storage, None, None, all).map(|entry| {
        let ((v, d), i) = entry.unwrap();
        format!(
            "d {} {} {} {} {}",
            operator(&v),
            account(&d),
            i.previous_period,
            i.stake,
            i.height
        )
    }));
    lines.extend(SLASHES.range(storage, None, None, all).map(|entry| {
        let ((v, height, period), fraction) = entry.unwrap();
        format!("s {} {height} {period} {fraction}", operator(&v))
    }));
    lines.extend(WITHDRAW_ADDRS.range(storage, None, None, all).map(|entry| {
        let (d, a) = entry.unwrap();
        format!("w {} {}", account(&d), account(&a))
    }));
    lines.sort();
    let hash = lines
        .join("\n")
        .bytes()
        .fold(0xcbf29ce484222325, |hash, b| {
            (hash ^ u64::from(b)).wrapping_mul(0x100000001b3)
        });
    format!("{hash:016x}")
}

fn replay(deps: &mut Deps, step: &Step) {
    answer(deps, &step.staking);
    let mut env = mock_env();
    env.block.height = step.height;
    let info = mock_info(&step.sender, &[]);
    let result = match step.entry.as_str() {
        "init" => instantiate(deps.as_mut(), env, info, msg(&step.msg))
            .map(|_| Response::new()),
        "execute" => execute(deps.as_mut(), env, info, msg(&step.msg)),
        "sudo" => sudo(deps.as_mut(), env, msg(&step.msg)),
        "query" => query(deps.as_ref(), env, msg(&step.msg))
            .map(|data| Response::new().set_data(data)),
        entry => panic!("unknown entry {entry}"),
    };
    // The bank refuses a blocked recipient, which fails the whole call.
    assert_eq!(result.is_ok(), step.ok, "{result:?}");
    let Ok(response) = result else { return };

    let data = response
        .data
        .map_or(json!(null), |data| from_json(data).unwrap());
    assert_eq!(data, step.data);
    let sends: Vec<Send> = response
        .messages
        .into_iter()
        .filter_map(|sub| match sub.msg {
            CosmosMsg::Custom(HostMsg::SendFromModule { to, amount }) => {
                Some(Send { to, amount })
            }
            CosmosMsg::Custom(HostMsg::SendFromCaller {
                from, amount, ..
            }) => {
                assert_eq!(from, step.sender);
                assert_eq!(
                    json!(amount),
                    step.msg["fund_community_pool"]["amount"]
                );
                None
            }
            other => panic!("unexpected message {other:?}"),
        })
        .collect();
    assert_eq!(sends, step.sends);
    let events: Vec<Event> = step
        .events
        .iter()
        .map(|event| {
            Event::new(&event.r#type).add_attributes(
                event.attrs.iter().map(|(k, v)| Attribute::new(k, v)),
            )
        })
        .collect();
    assert_eq!(response.events, events);
}

#[test]
fn matches_go_module() {
    // Set XDIST_TRACE to replay a longer recording.
    let trace = match std::env::var("XDIST_TRACE") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/trace.jsonl").to_string(),
    };
    let mut state = deps(String::new());
    for (i, line) in trace.lines().enumerate() {
        let step: Step = serde_json::from_str(line).unwrap();
        if step.entry == "init" {
            let account = &step.msg["config"]["module_account"];
            state = deps(account.as_str().unwrap().to_string());
        }
        let before = (!step.ok).then(|| copy(&state.storage));
        let label = format!("line {}: {}", i + 1, step.msg);
        let check = std::panic::AssertUnwindSafe(|| replay(&mut state, &step));
        std::panic::catch_unwind(check).unwrap_or_else(|_| panic!("{label}"));
        if let Some(before) = before {
            state.storage = before;
        }
        assert_eq!(state_hash(&state.storage), step.state, "{label}");
        let holdings: DecCoins = from_json(
            query(state.as_ref(), mock_env(), QueryMsg::Holdings {}).unwrap(),
        )
        .unwrap();
        let (whole, _) = holdings.truncate().unwrap();
        assert_eq!(
            crate::decimal::coins_to_string(&whole),
            step.balance,
            "{label}"
        );
    }
    // Hashes only prove something if the recording is not empty.
    assert!(trace.lines().count() > 500);
    assert!(!to_json_vec(&state_hash(&state.storage)).unwrap().is_empty());
}
