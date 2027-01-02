//! Replays operations that `testdata/vectors_test.go` ran on the Go keeper,
//! and requires the same results, events and final raw records.

use std::collections::BTreeMap;

use nibiru_std::cw::testing::{mock_env, mock_info};
use nibiru_std::cw::{DepsMut, Order, Storage};
use serde::Deserialize;
use serde_json::Value;

use crate::contract::{execute, instantiate, sudo};
use crate::msg::{Genesis, InstantiateMsg, NamedMinter};
use crate::state::Policy;
use crate::tests::{check_supply, mock, Store};

#[derive(Deserialize)]
struct Vectors {
    policy: Policy,
    minters: Vec<NamedMinter>,
    initial: BTreeMap<String, String>,
    steps: Vec<Step>,
    #[serde(rename = "final")]
    end: BTreeMap<String, String>,
}

#[derive(Deserialize)]
struct Step {
    #[serde(default)]
    sender: String,
    msg: Value,
    ok: bool,
    events: Vec<GoEvent>,
}

#[derive(Deserialize, Debug, PartialEq)]
struct GoEvent {
    #[serde(rename = "type")]
    ty: String,
    attributes: Vec<(String, String)>,
}

/// The records shared with the Go store: those under a one-byte namespace.
fn go_records(store: &Store) -> BTreeMap<String, String> {
    store
        .range(None, Some(&[0x10]), Order::Ascending)
        .map(|(key, value)| (hex::encode(key), hex::encode(value)))
        .collect()
}

#[test]
fn matches_the_go_keeper() {
    let vectors: Vectors =
        serde_json::from_str(include_str!("../testdata/vectors.json")).unwrap();
    let mut deps = mock();
    instantiate(
        deps.as_mut(),
        mock_env(),
        mock_info("host", &[]),
        InstantiateMsg {
            policy: vectors.policy,
            minters: vectors.minters,
            genesis: Genesis::default(),
        },
    )
    .unwrap();
    // An upgrade imports the Go records by copying them.
    for (key, value) in &vectors.initial {
        let decode = |text| hex::decode(text).unwrap();
        deps.storage.set(&decode(key), &decode(value));
    }
    crate::tests::import_net_wei(&mut deps.storage);

    let mut passed = 0;
    for (index, step) in vectors.steps.into_iter().enumerate() {
        let before = deps.storage.clone();
        let text = step.msg.to_string();
        let run = |deps: DepsMut| {
            if step.sender.is_empty() {
                let msg = serde_json::from_str(&text).unwrap();
                sudo(deps, mock_env(), msg)
            } else {
                let msg = serde_json::from_str(&text).unwrap();
                execute(deps, mock_env(), mock_info(&step.sender, &[]), msg)
            }
        };
        let result = run(deps.as_mut());
        assert_eq!(result.is_ok(), step.ok, "{index}: {text} {result:?}");
        let Ok(response) = result else {
            deps.storage = before;
            continue;
        };
        passed += 1;
        let events: Vec<_> = response
            .events
            .into_iter()
            .map(|event| GoEvent {
                ty: event.ty,
                attributes: event
                    .attributes
                    .into_iter()
                    .map(|attribute| (attribute.key, attribute.value))
                    .collect(),
            })
            .collect();
        assert_eq!(events, step.events, "{index}: {text}");
        check_supply(&deps.storage);
    }
    assert!(passed > 200, "only {passed} operations succeeded");
    assert_eq!(go_records(&deps.storage), vectors.end);
}
