//! Runs x-slashing against the real x-staking contract, passing their
//! messages, replies, queries and hooks as the host does.

use std::cell::RefCell;
use std::rc::Rc;

use nibiru_std::cw::testing::{
    mock_env, mock_info, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    from_json, to_json_binary, Binary, ContractResult, CosmosMsg, Env, Event,
    OwnedDeps, Reply, Response, SubMsgResponse, SubMsgResult, SystemResult,
    Timestamp, WasmMsg, WasmQuery,
};
use nibiru_std::xcontract::HostQuery;
use serde_json::{json, Value};
use x_staking::types::{cons_addr, AccAddr, ConsAddr, ValAddr, Validator};

use crate::error::ContractError;

type Deps = OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery>;

const SECOND: u64 = 1_000_000_000;

fn staking_address() -> String {
    AccAddr(vec![8; 32]).to_string()
}

fn slashing_address() -> String {
    AccAddr(vec![9; 32]).to_string()
}

fn registry() -> MockQuerier<HostQuery> {
    MockQuerier::new(&[]).with_custom_handler(|HostQuery::XContract { role }| {
        let address = match role.as_str() {
            "x/staking" => Some(staking_address()),
            "x/slashing" => Some(slashing_address()),
            _ => None,
        };
        SystemResult::Ok(ContractResult::Ok(to_json_binary(&address).unwrap()))
    })
}

fn deps(querier: MockQuerier<HostQuery>) -> Deps {
    OwnedDeps {
        storage: MockStorage::default(),
        api: MockApi::default(),
        querier,
        custom_query_type: Default::default(),
    }
}

fn message<T: serde::de::DeserializeOwned>(value: Value) -> T {
    from_json(value.to_string().as_bytes()).unwrap()
}

struct Host {
    staking: Rc<RefCell<Deps>>,
    slashing: Deps,
    env: Env,
}

impl Host {
    fn new() -> Self {
        let staking = Rc::new(RefCell::new(deps(registry())));
        let mut querier = registry();
        let target = staking.clone();
        querier.update_wasm(move |request| {
            let WasmQuery::Smart { contract_addr, msg } = request else {
                panic!("unexpected query {request:?}");
            };
            assert_eq!(*contract_addr, staking_address());
            let answer = x_staking::contract::query(
                target.borrow().as_ref(),
                mock_env(),
                from_json(msg).unwrap(),
            );
            SystemResult::Ok(ContractResult::Ok(answer.unwrap()))
        });
        let mut host = Self {
            staking,
            slashing: deps(querier),
            env: mock_env(),
        };
        host.at(10);
        x_staking::contract::instantiate(
            host.staking.borrow_mut().as_mut(),
            host.env.clone(),
            mock_info("host", &[]),
            message(json!({"params": {
                "unbonding_time": (1_000 * SECOND).to_string(),
                "max_validators": 21,
                "max_entries": 7,
                "historical_entries": 0,
                "bond_denom": "unibi",
                "min_commission_rate": "0",
            }})),
        )
        .unwrap();
        crate::contract::instantiate(
            host.slashing.as_mut(),
            host.env.clone(),
            mock_info("host", &[]),
            message(json!({
                "authority": "gov",
                "params": {
                    "signed_blocks_window": "4",
                    "min_signed_per_window": "0.5",
                    "downtime_jail_duration_ns": (60 * SECOND).to_string(),
                    "slash_fraction_double_sign": "0.05",
                    "slash_fraction_downtime": "0.01",
                },
                "signing_infos": [],
                "evidence": [],
            })),
        )
        .unwrap();
        host
    }

    /// Blocks are one second apart.
    fn at(&mut self, height: u64) {
        self.env.block.height = height;
        self.env.block.time =
            Timestamp::from_nanos((1_790_000_000 + height) * SECOND);
    }

    fn stake(&mut self, sender: &str, msg: Value) -> Option<Binary> {
        x_staking::contract::execute(
            self.staking.borrow_mut().as_mut(),
            self.env.clone(),
            mock_info(sender, &[]),
            message(msg),
        )
        .unwrap()
        .data
    }

    fn slashing_sudo(&mut self, msg: Value) -> Vec<Event> {
        let response = crate::contract::sudo(
            self.slashing.as_mut(),
            self.env.clone(),
            message(msg),
        )
        .unwrap();
        self.dispatch(response)
    }

    /// Applies messages to x-staking and returns replies, in order.
    fn dispatch(&mut self, mut response: Response) -> Vec<Event> {
        let mut events = std::mem::take(&mut response.events);
        while let Some(sub) = response.messages.pop() {
            assert!(response.messages.is_empty());
            let CosmosMsg::Wasm(WasmMsg::Execute {
                contract_addr, msg, ..
            }) = sub.msg
            else {
                panic!("unexpected message {:?}", sub.msg);
            };
            assert_eq!(contract_addr, staking_address());
            let data = self.stake(&slashing_address(), from_json(&msg).unwrap());
            if sub.id == 0 {
                break; // an unjail asks for no reply
            }
            let data = data.unwrap();
            // MsgExecuteContractResponse: field 1, length, bytes.
            let mut wrapped = vec![10, data.len() as u8];
            wrapped.extend_from_slice(&data);
            response = crate::contract::reply(
                self.slashing.as_mut(),
                self.env.clone(),
                Reply {
                    id: sub.id,
                    result: SubMsgResult::Ok(SubMsgResponse {
                        events: vec![],
                        data: Some(wrapped.into()),
                    }),
                },
            )
            .unwrap();
            events.append(&mut response.events);
        }
        events
    }

    /// Ends a block and passes on the bonded hooks as x-staking wrote them.
    fn end_block(&mut self) -> usize {
        let response = x_staking::contract::sudo(
            self.staking.borrow_mut().as_mut(),
            self.env.clone(),
            message(json!({"end_block": {}})),
        )
        .unwrap();
        let mut bonded = 0;
        for sub in response.messages {
            let CosmosMsg::Custom(effects) = sub.msg else {
                panic!("unexpected message {:?}", sub.msg);
            };
            for effect in serde_json::to_value(effects).unwrap()["staking"]
                .as_array()
                .unwrap()
            {
                if !effect["hook"]["after_validator_bonded"].is_null() {
                    self.slashing_sudo(effect.clone());
                    bonded += 1;
                }
            }
        }
        bonded
    }

    fn unjail(&mut self, operator: &AccAddr) -> Result<(), ContractError> {
        let response = crate::contract::execute(
            self.slashing.as_mut(),
            self.env.clone(),
            mock_info(&operator.to_string(), &[]),
            message(json!({"unjail": {}})),
        )?;
        self.dispatch(response);
        Ok(())
    }

    fn validator(&self, operator: &ValAddr) -> Validator {
        let data = x_staking::contract::query(
            self.staking.borrow().as_ref(),
            self.env.clone(),
            message(json!({"validator": {"operator": operator}})),
        );
        from_json::<Option<Validator>>(data.unwrap())
            .unwrap()
            .unwrap()
    }
}

struct Operator {
    account: AccAddr,
    operator: ValAddr,
    cons: ConsAddr,
}

fn create(host: &mut Host, id: u8) -> Operator {
    let pubkey = [id; 32];
    let account = AccAddr(vec![id; 20]);
    host.stake(
        &account.to_string(),
        json!({"create_validator": {
            "description": {"moniker": "v", "identity": "", "website": "",
                "security_contact": "", "details": ""},
            "commission": {"rate": "0", "max_rate": "0", "max_change_rate": "0"},
            "min_self_delegation": "1",
            "pubkey": Binary::from(pubkey),
            "value": coin(10_000_000),
        }}),
    );
    Operator {
        account,
        operator: ValAddr(vec![id; 20]),
        cons: cons_addr(&pubkey),
    }
}

fn coin(amount: u64) -> Value {
    json!({"denom": "unibi", "amount": amount.to_string()})
}

fn vote(validator: &Operator, power: u64, signed: bool) -> Value {
    json!({
        "address": Binary::from(validator.cons.0.clone()),
        "power": power.to_string(),
        "signed": signed,
    })
}

fn begin(votes: Vec<Value>, evidence: Vec<Value>) -> Value {
    json!({"begin_block": {
        "votes": votes, "evidence": evidence, "evidence_max_age": null,
    }})
}

fn attribute<'a>(event: &'a Event, key: &str) -> &'a str {
    let found = event.attributes.iter().find(|a| a.key == key);
    &found.unwrap().value
}

#[test]
fn slash_jail_unjail_and_tombstone_with_the_real_staking_contract() {
    let mut host = Host::new();
    let a = create(&mut host, 1);
    let b = create(&mut host, 2);
    assert_eq!(host.end_block(), 2);

    // Validator a misses every block. Both bonded at height 10.
    for height in 11..=14 {
        host.at(height);
        let votes = vec![vote(&a, 10, false), vote(&b, 10, true)];
        let events = host.slashing_sudo(begin(votes, vec![]));
        assert_eq!(events.len(), 1);
        assert_eq!(events[0].ty, "liveness");
    }
    // b's operator moves 5 NIBI of stake from a to b, then requires all of it.
    let sender = b.account.to_string();
    host.stake(
        &sender,
        json!({"delegate": {"validator": a.operator, "amount": coin(5_000_000)}}),
    );
    host.stake(
        &sender,
        json!({"begin_redelegate": {"validator_src": a.operator,
            "validator_dst": b.operator, "amount": coin(5_000_000)}}),
    );
    host.stake(
        &sender,
        json!({"edit_validator": {
            "description": {"moniker": "v", "identity": "", "website": "",
                "security_contact": "", "details": ""},
            "commission_rate": null, "min_self_delegation": "15000000"}}),
    );
    host.end_block();

    // At height 15 a is past the window. The 1% slash takes 50,000 from the
    // stake that moved to b, which jails b before its own vote counts.
    host.at(15);
    let votes = vec![vote(&a, 10, false), vote(&b, 10, false)];
    let events = host.slashing_sudo(begin(votes, vec![]));
    let kinds: Vec<_> = events.iter().map(|e| e.ty.as_str()).collect();
    assert_eq!(kinds, ["liveness", "slash"]);
    assert_eq!(attribute(&events[1], "burned_coins"), "50000");
    assert_eq!(attribute(&events[1], "address"), a.cons.to_string());
    let (slashed, exposed) =
        (host.validator(&a.operator), host.validator(&b.operator));
    assert_eq!(slashed.tokens.u128(), 9_950_000);
    assert_eq!(exposed.tokens.u128(), 14_950_000);
    assert!(slashed.jailed && exposed.jailed);

    // The jail ends 60 seconds after height 15.
    host.at(74);
    let error = host.unjail(&a.account).unwrap_err();
    assert_eq!(error, ContractError::ValidatorJailed);
    let error = host.unjail(&b.account).unwrap_err();
    assert!(matches!(error, ContractError::SelfDelegationTooLow { .. }));
    host.at(75);
    host.unjail(&a.account).unwrap();
    assert!(!host.validator(&a.operator).jailed);
    let error = host.unjail(&a.account).unwrap_err();
    assert_eq!(error, ContractError::ValidatorNotJailed);

    // A double sign takes 5% of 10 NIBI and ends the validator for good.
    host.end_block();
    host.at(76);
    let evidence = json!({
        "consensus_address": Binary::from(a.cons.0.clone()),
        "height": "75", "power": "10",
        "time_ns": (1_790_000_075 * SECOND).to_string(),
    });
    let events = host.slashing_sudo(begin(vec![], vec![evidence]));
    assert_eq!(attribute(&events[0], "reason"), "double_sign");
    assert_eq!(attribute(&events[0], "burned_coins"), "500000");
    assert_eq!(attribute(&events[1], "jailed"), a.cons.to_string());
    let tombstoned = host.validator(&a.operator);
    assert_eq!(tombstoned.tokens.u128(), 9_450_000);
    assert!(tombstoned.jailed);
    host.at(1_000_000);
    let error = host.unjail(&a.account).unwrap_err();
    assert_eq!(error, ContractError::ValidatorJailed);
}
