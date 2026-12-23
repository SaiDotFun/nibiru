//! Replays what the Go distribution keeper did. See `parity/trace_test.go`.
use nibiru_std::cw::{
    from_json,
    testing::{mock_env, mock_info, MockApi, MockQuerier, MockStorage},
    Attribute, ContractResult, CosmosMsg, Order, OwnedDeps, Storage,
    SystemResult, Timestamp, Uint128, WasmQuery,
};
use serde::{de::DeserializeOwned, Deserialize};
use serde_json::{json, Value};

use x_staking::types::{Commission, CommissionRates};

use super::*;
use crate::coins::Coin;
use crate::state::{Config, HISTORICAL, STARTING_INFOS};

pub type Deps =
    OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery>;

/// Deps whose host registers "staking" and blocks one address.
pub fn deps(blocked: AccAddr) -> Deps {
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

/// A validator in the staking contract. Its consensus address has the same
/// bytes as its operator address.
pub fn validator(
    operator: ValAddr,
    tokens: Uint128,
    delegator_shares: Dec,
    rate: Dec,
) -> Validator {
    let commission = Commission {
        commission_rates: CommissionRates {
            rate,
            max_rate: Dec::ONE,
            max_change_rate: Dec::ONE,
        },
        update_time: Timestamp::from_nanos(0),
    };
    Validator {
        tokens,
        delegator_shares,
        ..Validator::new(
            operator,
            [0; 32],
            Default::default(),
            commission,
            Uint128::one(),
        )
    }
}

#[derive(Deserialize)]
struct Init {
    config: Config,
    params: Params,
}

/// The records that the state import writes for a chain without rewards.
pub fn init_state(storage: &mut MockStorage, config: Config, params: Params) {
    CONFIG.save(storage, &config).unwrap();
    PARAMS.save(storage, &params).unwrap();
    COMMUNITY_POOL.save(storage, &DecCoins::default()).unwrap();
}

/// Answers x-staking's queries from this state. Pages hold two delegations.
pub fn serve_staking(
    deps: &mut Deps,
    validators: Vec<Validator>,
    delegations: Vec<Delegation>,
) {
    deps.querier.update_wasm(move |query| {
        let WasmQuery::Smart { contract_addr, msg } = query else {
            panic!("unexpected query {query:?}")
        };
        assert_eq!(contract_addr, "staking");
        let find =
            |bytes: &[u8]| validators.iter().find(|v| v.operator.0 == bytes);
        let answer =
            match from_json(msg).unwrap() {
                StakingQuery::Validator { operator } => {
                    to_json_binary(&find(&operator.0))
                }
                StakingQuery::ValidatorsByConsAddr { cons_addrs } => {
                    let found: Vec<_> =
                        cons_addrs.iter().map(|a| find(&a.0)).collect();
                    to_json_binary(&found)
                }
                StakingQuery::Delegation {
                    delegator,
                    validator,
                } => to_json_binary(&delegations.iter().find(|d| {
                    d.delegator == delegator && d.validator == validator
                })),
                StakingQuery::DelegatorDelegations {
                    delegator,
                    start_after,
                    ..
                } => to_json_binary(
                    &delegations
                        .iter()
                        .filter(|d| {
                            d.delegator == delegator
                                && Some(&d.validator) > start_after.as_ref()
                        })
                        .take(2)
                        .collect::<Vec<_>>(),
                ),
                other => panic!("unexpected query {other:?}"),
            };
        SystemResult::Ok(ContractResult::Ok(answer.unwrap()))
    });
}

#[derive(Deserialize, Default)]
struct StakingState {
    validators: Vec<TraceValidator>,
    delegations: Vec<Delegation>,
}

#[derive(Deserialize)]
struct TraceValidator {
    operator: ValAddr,
    tokens: Uint128,
    delegator_shares: Dec,
    rate: Dec,
}

#[derive(Deserialize)]
struct Step {
    height: u64,
    entry: String,
    #[serde(default)]
    sender: String,
    msg: Value,
    #[serde(default)]
    staking: StakingState,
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
    to: AccAddr,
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
    let account = |bytes: &[u8]| AccAddr(bytes.to_vec());
    let operator = |bytes: &[u8]| ValAddr(bytes.to_vec());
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

fn replay(deps: &mut Deps, step: Step) {
    let validators = step.staking.validators.into_iter();
    let validators = validators
        .map(|v| validator(v.operator, v.tokens, v.delegator_shares, v.rate))
        .collect();
    serve_staking(deps, validators, step.staking.delegations);
    let mut env = mock_env();
    env.block.height = step.height;
    let info = mock_info(&step.sender, &[]);
    let result = match step.entry.as_str() {
        "init" => {
            let init: Init = msg(&step.msg);
            init_state(&mut deps.storage, init.config, init.params);
            Ok(Response::new())
        }
        "execute" => execute(deps.as_mut(), env, info, msg(&step.msg)),
        "sudo" => sudo(deps.as_mut(), env, msg(&step.msg)),
        "hooks" => {
            let mut all = Response::new();
            for hook in step.msg.as_array().unwrap() {
                let response =
                    sudo(deps.as_mut(), env.clone(), msg(hook)).unwrap();
                all.messages.extend(response.messages);
                all.events.extend(response.events);
            }
            Ok(all)
        }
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
                assert_eq!(from.to_string(), step.sender);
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
    let mut state = deps(AccAddr(vec![]));
    for (i, line) in trace.lines().enumerate() {
        let step: Step = serde_json::from_str(line).unwrap();
        if step.entry == "init" {
            let account = &step.msg["config"]["module_account"];
            state = deps(msg(account));
        }
        let before = (!step.ok).then(|| copy(&state.storage));
        let label = format!("line {}: {}", i + 1, step.msg);
        let (hash, balance) = (step.state.clone(), step.balance.clone());
        let check = std::panic::AssertUnwindSafe(|| replay(&mut state, step));
        std::panic::catch_unwind(check).unwrap_or_else(|_| panic!("{label}"));
        if let Some(before) = before {
            state.storage = before;
        }
        assert_eq!(state_hash(&state.storage), hash, "{label}");
        let holdings: DecCoins = from_json(
            query(state.as_ref(), mock_env(), QueryMsg::Holdings {}).unwrap(),
        )
        .unwrap();
        let (whole, _) = holdings.truncate().unwrap();
        assert_eq!(crate::coins::coins_to_string(&whole), balance, "{label}");
    }
    assert!(trace.lines().count() > 500);
}
