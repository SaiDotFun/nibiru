//! Replays the operations that x-bank's `vectors_test.go` ran on the Go
//! keeper, starting from its records as `convert.go` converts them. Requires
//! the same results and events, and the converted final records.

use std::collections::BTreeMap;

use nibiru_std::cw::testing::{mock_dependencies, mock_env, mock_info};
use nibiru_std::cw::{Int256, Order, Storage, Uint256};
use serde::Deserialize;
use serde_json::Value;

use crate::contract::{execute, instantiate, sudo};
use crate::msg::{Genesis, InstantiateMsg, NamedMinter};
use crate::state::{self, Policy, NET_WEI, NIBI, POLICY, WEI_PER_UNIBI};
use crate::tests::records;

type Records = BTreeMap<String, String>;

#[derive(Deserialize)]
struct Vectors {
    policy: Policy,
    minters: Vec<NamedMinter>,
    steps: Vec<Step>,
}

#[derive(Deserialize)]
struct Converted {
    initial: Records,
    #[serde(rename = "final")]
    end: Records,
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

/// NIBI held by all accounts minus its supply, in wei.
fn net_wei(store: &dyn Storage) -> Int256 {
    let one = Uint256::from(WEI_PER_UNIBI);
    let mut held = Uint256::zero();
    for account in state::holders(store, NIBI, None, u32::MAX).unwrap() {
        held += state::balance(store, &account, NIBI).unwrap() * one;
    }
    for (_, wei) in state::wei_remainders(store, None, u32::MAX).unwrap() {
        held += wei;
    }
    let supply = state::supply(store, NIBI).unwrap() * one;
    let int = |n: Uint256| Int256::from_be_bytes(n.to_be_bytes());
    int(held) - int(supply)
}

#[test]
fn matches_the_go_keeper() {
    let vectors: Vectors = serde_json::from_str(include_str!(
        "../../x-bank/testdata/vectors.json"
    ))
    .unwrap();
    let converted: Converted =
        serde_json::from_str(include_str!("../testdata/keeper.json")).unwrap();
    let mut deps = mock_dependencies();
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
    for (key, value) in &converted.initial {
        let decode = |text| hex::decode(text).unwrap();
        deps.storage.set(&decode(key), &decode(value));
    }
    let net = net_wei(&deps.storage);
    NET_WEI.save(&mut deps.storage, &net).unwrap();

    let mut passed = 0;
    for (index, step) in vectors.steps.into_iter().enumerate() {
        let before = records(&deps);
        let text = step.msg.to_string();
        let result = if step.sender.is_empty() {
            let msg = serde_json::from_str(&text).unwrap();
            sudo(deps.as_mut(), mock_env(), msg)
        } else {
            let msg = serde_json::from_str(&text).unwrap();
            let info = mock_info(&step.sender, &[]);
            execute(deps.as_mut(), mock_env(), info, msg)
        };
        assert_eq!(result.is_ok(), step.ok, "{index}: {text} {result:?}");
        let Ok(response) = result else {
            // The host drops the writes of a failed call.
            deps = mock_dependencies();
            for (key, value) in before {
                deps.storage.set(&key, &value);
            }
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
        let stored = NET_WEI.load(&deps.storage).unwrap();
        assert_eq!(net_wei(&deps.storage), stored, "{index}: {text}");
    }
    assert!(passed > 200, "only {passed} operations succeeded");

    // The records that have no Go counterpart.
    POLICY.remove(&mut deps.storage);
    NET_WEI.remove(&mut deps.storage);
    state::MINTER.clear(&mut deps.storage);
    let end: Records = deps
        .storage
        .range(None, None, Order::Ascending)
        .map(|(key, value)| (hex::encode(key), hex::encode(value)))
        .collect();
    assert_eq!(end, converted.end);
}
