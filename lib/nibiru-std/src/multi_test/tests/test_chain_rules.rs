//! Runs the cases in `testdata/wasm_response_cases.json`, which the chain's Go
//! test `x/wasm/keeper/response_cases_test.go` runs against the real keeper.

use crate::cw::{
    from_json, to_json_binary, Addr, Attribute, BankMsg, Binary, Coin,
    CosmosMsg, Deps, DepsMut, Empty, Env, Event, MessageInfo, Reply, Response,
    StdError, StdResult, SubMsg, SubMsgResult, WasmMsg,
};
use crate::multi_test::error::Error;
use crate::multi_test::{App, BankSudo, ContractWrapper, Executor};
use serde::{Deserialize, Serialize};

#[derive(Deserialize)]
struct Cases {
    events: Vec<EventCase>,
    reply_events: Vec<ReplyEventCase>,
    redacted_errors: Vec<RedactedError>,
}

#[derive(Deserialize)]
struct EventCase {
    name: String,
    path: String,
    #[serde(rename = "type", default)]
    ty: String,
    attributes: Vec<(String, String)>,
    #[serde(default)]
    error: String,
    #[serde(default)]
    want_type: String,
    #[serde(default)]
    want_attributes: Vec<(String, String)>,
}

#[derive(Deserialize)]
struct ReplyEventCase {
    name: String,
    message: String,
    #[serde(default)]
    attributes: Vec<(String, String)>,
    /// The type and the attributes of each event that the reply receives.
    want: Vec<(String, Vec<(String, String)>)>,
}

#[derive(Deserialize)]
struct RedactedError {
    failure: String,
    error: String,
}

fn cases() -> Cases {
    serde_json::from_str(include_str!(
        "../../../testdata/wasm_response_cases.json"
    ))
    .unwrap()
}

/// Builds attributes without the debug-only `_` check in `Attribute::new`.
fn raw_attributes(pairs: &[(String, String)]) -> Vec<Attribute> {
    pairs
        .iter()
        .map(|(key, value)| Attribute {
            key: key.clone(),
            value: value.clone(),
        })
        .collect()
}

#[test]
fn events_match_the_chain() {
    let mut suite = ProbeSuite::new();
    let contract = suite.target.clone();

    for case in cases().events {
        let name = &case.name;
        let attributes = raw_attributes(&case.attributes);
        let (want_type, msg) = if case.path == "root" {
            let events = vec![];
            ("wasm".to_string(), Probe::Emit { attributes, events })
        } else {
            let mut event = Event::new(case.ty.clone());
            event.attributes = attributes;
            let (attributes, events) = (vec![], vec![event]);
            let ty = format!("wasm-{}", case.want_type);
            (ty, Probe::Emit { attributes, events })
        };

        let owner = suite.owner.clone();
        let result =
            suite
                .app
                .execute_contract(owner, contract.clone(), &msg, &[]);
        if !case.error.is_empty() {
            let error: Error = result.expect_err(name).downcast().unwrap();
            assert_eq!(error.to_string(), case.error, "{name}");
            continue;
        }

        let mut want =
            vec![("_contract_address".to_string(), contract.to_string())];
        want.extend(case.want_attributes);
        let mut event = Event::new(want_type);
        event.attributes = raw_attributes(&want);
        assert_eq!(result.expect(name).events[1..], [event], "{name}");
    }
}

/// What the probe contract does when it is called.
#[derive(
    Serialize, Deserialize, Clone, Debug, PartialEq, schemars::JsonSchema,
)]
#[serde(rename_all = "snake_case")]
enum Probe {
    Nothing {},
    Fail {},
    EmitInvalidEvent {},
    /// Responds with exactly these values. The methods of `Response` would merge
    /// repeated keys first, which contracts built with other libraries do not do.
    Emit {
        attributes: Vec<Attribute>,
        events: Vec<Event>,
    },
    /// Sends a message and records the error or the events that the reply receives.
    Send(CosmosMsg),
    /// Sends messages in order and fails when one of them fails.
    SendOrFail(CosmosMsg),
    /// Queries a contract and records the error.
    Query {
        contract: String,
    },
}

fn run_probe(deps: Deps, msg: Probe) -> StdResult<Response> {
    let mut res = Response::new();
    match msg {
        Probe::Nothing {} => Ok(res),
        Probe::Fail {} => Err(StdError::generic_err("secret detail")),
        Probe::EmitInvalidEvent {} => Ok(res.add_event(Event::new("ab"))),
        Probe::Emit { attributes, events } => {
            res.attributes = attributes;
            res.events = events;
            Ok(res)
        }
        Probe::Send(msg) => Ok(res.add_submessage(SubMsg::reply_always(msg, 0))),
        Probe::SendOrFail(msg) => Ok(res.add_message(msg)),
        Probe::Query { contract } => {
            let error = deps
                .querier
                .query_wasm_smart::<Empty>(contract, &Probe::Fail {})
                .unwrap_err();
            Ok(res.add_attribute("seen_error", error.to_string()))
        }
    }
}

fn probe_reply(_: DepsMut, _: Env, reply: Reply) -> StdResult<Response> {
    Ok(match reply.result {
        SubMsgResult::Ok(res) => {
            Response::new().set_data(to_json_binary(&res.events)?)
        }
        SubMsgResult::Err(error) => {
            Response::new().add_attribute("seen_error", error)
        }
    })
}

fn probe_query(_: Deps, _: Env, _: Probe) -> StdResult<Binary> {
    Err(StdError::generic_err("secret detail"))
}

struct ProbeSuite {
    app: App,
    owner: Addr,
    code_id: u64,
    /// Receives the test's messages.
    caller: Addr,
    /// Is called by `caller`, which is also its admin.
    target: Addr,
}

impl ProbeSuite {
    fn new() -> Self {
        let mut app = App::default();
        let owner = app.api().addr_make("owner");
        let contract = ContractWrapper::new(
            |deps: DepsMut, _: Env, _: MessageInfo, msg: Probe| {
                run_probe(deps.as_ref(), msg)
            },
            |deps: DepsMut, _: Env, _: MessageInfo, msg: Probe| {
                run_probe(deps.as_ref(), msg)
            },
            probe_query,
        )
        .with_migrate(|deps: DepsMut, _: Env, msg: Probe| {
            run_probe(deps.as_ref(), msg)
        })
        .with_reply(probe_reply);
        let code_id = app.store_code(Box::new(contract));
        let [caller, target] = ["caller", "target"].map(|label| {
            app.instantiate_contract(
                code_id,
                owner.clone(),
                &Probe::Nothing {},
                &[],
                label,
                Some(owner.to_string()),
            )
            .unwrap()
        });
        app.execute(
            owner.clone(),
            WasmMsg::UpdateAdmin {
                contract_addr: target.to_string(),
                admin: caller.to_string(),
            }
            .into(),
        )
        .unwrap();
        Self {
            app,
            owner,
            code_id,
            caller,
            target,
        }
    }

    fn execute_target(&self, msg: &Probe) -> CosmosMsg {
        WasmMsg::Execute {
            contract_addr: self.target.to_string(),
            msg: to_json_binary(msg).unwrap(),
            funds: vec![],
        }
        .into()
    }

    /// An instantiation that fails in the contract if the code exists.
    fn instantiate(&self, code_id: u64) -> CosmosMsg {
        WasmMsg::Instantiate {
            admin: None,
            code_id,
            msg: to_json_binary(&Probe::Fail {}).unwrap(),
            funds: vec![],
            label: "probe".to_string(),
        }
        .into()
    }

    /// Runs `msg` on the caller and returns the errors that contracts saw.
    fn seen_errors(&mut self, msg: &Probe) -> Vec<String> {
        self.app
            .execute_contract(self.owner.clone(), self.caller.clone(), msg, &[])
            .unwrap()
            .events
            .into_iter()
            .flat_map(|event| event.attributes)
            .filter(|attr| attr.key == "seen_error")
            .map(|attr| attr.value)
            .collect()
    }
}

/// A transfer of funds that contracts in this suite do not hold by default.
fn transfer(to: &Addr) -> CosmosMsg {
    BankMsg::Send {
        to_address: to.to_string(),
        amount: vec![Coin::new(1u128, "unibi")],
    }
    .into()
}

#[test]
fn replies_see_the_events_of_the_chain() {
    let mut suite = ProbeSuite::new();
    let funds = vec![Coin::new(1u128, "unibi")];
    suite
        .app
        .sudo(
            BankSudo::Mint {
                to_address: suite.caller.to_string(),
                amount: funds,
            }
            .into(),
        )
        .unwrap();
    for case in cases().reply_events {
        let msg = match case.message.as_str() {
            "bank" => transfer(&suite.owner),
            "execute" => suite.execute_target(&Probe::Emit {
                attributes: raw_attributes(&case.attributes),
                events: vec![],
            }),
            other => panic!("unknown message {other}"),
        };
        let data = suite
            .app
            .execute_contract(
                suite.owner.clone(),
                suite.caller.clone(),
                &Probe::Send(msg),
                &[],
            )
            .unwrap()
            .data
            .unwrap();
        let got: Vec<Event> = from_json(data).unwrap();
        let want: Vec<Event> = case
            .want
            .into_iter()
            .map(|(ty, mut attributes)| {
                for (_, value) in &mut attributes {
                    *value = value.replace("{contract}", suite.target.as_str());
                }
                let mut event = Event::new(ty);
                event.attributes = raw_attributes(&attributes);
                event
            })
            .collect();
        assert_eq!(got, want, "{}", case.name);
    }
}

#[test]
fn contracts_see_the_error_codes_of_the_chain() {
    let mut suite = ProbeSuite::new();
    let fail = to_json_binary(&Probe::Fail {}).unwrap();
    for case in cases().redacted_errors {
        let target = suite.target.to_string();
        let msg = match case.failure.as_str() {
            "instantiate" => Probe::Send(suite.instantiate(suite.code_id)),
            "missing code" => Probe::Send(suite.instantiate(suite.code_id + 1)),
            "execute" => Probe::Send(suite.execute_target(&Probe::Fail {})),
            "migrate" => Probe::Send(
                WasmMsg::Migrate {
                    contract_addr: target,
                    new_code_id: suite.code_id,
                    msg: fail.clone(),
                }
                .into(),
            ),
            "event" => {
                Probe::Send(suite.execute_target(&Probe::EmitInvalidEvent {}))
            }
            "missing contract" => Probe::Send(
                WasmMsg::Execute {
                    contract_addr: suite
                        .app
                        .api()
                        .addr_make("nobody")
                        .to_string(),
                    msg: fail.clone(),
                    funds: vec![],
                }
                .into(),
            ),
            "query" => Probe::Query { contract: target },
            other => panic!("unknown failure {other}"),
        };
        let want = match case.failure.as_str() {
            "query" => {
                format!("Generic error: Querier contract error: {}", case.error)
            }
            _ => case.error,
        };
        assert_eq!(suite.seen_errors(&msg), [want], "{}", case.failure);
    }
}

// The chain passes this error to the contract as it is (function
// `QueryHandler.Query` in `x/wasm/keeper/query_plugins.go`).
#[test]
fn a_query_names_a_missing_contract() {
    let mut suite = ProbeSuite::new();
    let contract = suite.app.api().addr_make("nobody").to_string();
    let want = format!(
        "Generic error: Querier system error: No such contract: {contract}"
    );
    assert_eq!(suite.seen_errors(&Probe::Query { contract }), [want]);
}

#[test]
fn code_ids_do_not_have_to_be_consecutive() {
    let mut suite = ProbeSuite::new();
    let creator = suite.owner.clone();
    let contract = || {
        Box::new(
            ContractWrapper::new(
                |_: DepsMut, _: Env, _: MessageInfo, _: Empty| {
                    StdResult::Ok(Response::<Empty>::new())
                },
                |_: DepsMut, _: Env, _: MessageInfo, _: Empty| {
                    StdResult::Ok(Response::<Empty>::new())
                },
                |_: Deps, _: Env, _: Empty| StdResult::Ok(Binary::default()),
            )
            .with_migrate(|_: DepsMut, _: Env, _: Empty| {
                StdResult::Ok(Response::<Empty>::new())
            }),
        )
    };
    for code_id in [10, 20] {
        suite
            .app
            .store_code_with_id(creator.clone(), code_id, contract())
            .unwrap();
    }

    let owner = suite.owner.clone();
    let admin = Some(owner.to_string());
    let address = suite
        .app
        .instantiate_contract(10, owner.clone(), &Empty {}, &[], "label", admin)
        .unwrap();
    suite
        .app
        .migrate_contract(owner, address, &Empty {}, 20)
        .unwrap();

    // ID 2 is missing although three codes are stored.
    assert_eq!(
        suite.seen_errors(&Probe::Send(suite.instantiate(2))),
        ["codespace: wasm, code: 28"]
    );
    // The chain rejects ID 0 with a code of the SDK.
    assert_eq!(
        suite.seen_errors(&Probe::Send(suite.instantiate(0))),
        ["codespace: undefined, code: 1"]
    );
}

#[test]
fn the_innermost_failure_sets_the_code() {
    let mut suite = ProbeSuite::new();
    let unknown = "codespace: undefined, code: 1";
    let transfer = transfer(&suite.owner);

    // A failed transfer is not a contract failure, directly or one call down.
    assert_eq!(suite.seen_errors(&Probe::Send(transfer.clone())), [unknown]);
    let nested = suite.execute_target(&Probe::SendOrFail(transfer.clone()));
    assert_eq!(suite.seen_errors(&Probe::Send(nested)), [unknown]);

    // A failure that a reply already handled does not leak into a later one.
    let handled = suite
        .execute_target(&Probe::Send(suite.execute_target(&Probe::Fail {})));
    assert_eq!(
        suite.seen_errors(&Probe::Send(handled)),
        ["codespace: wasm, code: 5"]
    );
    assert_eq!(suite.seen_errors(&Probe::Send(transfer)), [unknown]);
}

#[test]
fn callers_outside_a_contract_see_the_full_error() {
    let mut suite = ProbeSuite::new();
    let error = suite
        .app
        .wrap()
        .query_wasm_smart::<Empty>(&suite.target, &Probe::Fail {})
        .unwrap_err();
    assert!(error.to_string().contains("secret detail"), "{error}");

    let error = suite
        .app
        .execute_contract(suite.owner, suite.target, &Probe::Fail {}, &[])
        .unwrap_err();
    assert_eq!(
        error.downcast::<StdError>().unwrap(),
        StdError::generic_err("secret detail")
    );
}
