//! Runs stores written by the Go module through import and tally. Regenerate
//! them with `testdata/parity`, or name another file in `X_GOV_PARITY`.

use std::collections::BTreeMap;

use nibiru_std::cw::testing::{
    mock_dependencies, mock_env, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    coins, from_json, to_json_binary, ContractResult, Decimal256, Env,
    OwnedDeps, SystemResult, Uint256, WasmQuery,
};
use serde::Deserialize;

use super::*;
use crate::{
    state::{load_messages, Config},
    tally::{
        current, step_by, StakingQuery, TallyDelegationsResponse,
        TallyOutcome, TallyValidator, TallyValidatorsResponse,
    },
};

#[derive(Clone, Deserialize)]
struct Case {
    records: Vec<(Binary, Binary)>,
    bonded_tokens: Uint256,
    validators: Vec<TallyValidator>,
    delegations: BTreeMap<String, Vec<(String, Decimal256)>>,
    passes: bool,
    burn: bool,
    result: GoResult,
}

#[derive(Clone, Deserialize)]
struct GoResult {
    yes_count: Uint256,
    abstain_count: Uint256,
    no_count: Uint256,
    no_with_veto_count: Uint256,
}

type TestDeps = OwnedDeps<MockStorage, MockApi, MockQuerier>;

const VOTING_ID: u64 = 7;

fn cases() -> Vec<Case> {
    let text = match std::env::var("X_GOV_PARITY") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/parity.json").to_owned(),
    };
    serde_json::from_str(&text).unwrap()
}

fn setup(case: &Case) -> TestDeps {
    let mut deps = mock_dependencies();
    let gov_account = Addr::unchecked("gov");
    CONFIG
        .save(
            &mut deps.storage,
            &Config {
                gov_account: gov_account.clone(),
                staking: Addr::unchecked("staking"),
                max_metadata_len: 255,
                execution_gas_limit: 1,
            },
        )
        .unwrap();
    deps.querier
        .update_balance(gov_account, coins(u128::MAX, "unibi"));
    let case = case.clone();
    deps.querier.update_wasm(move |query| {
        let WasmQuery::Smart { contract_addr, msg } = query else {
            panic!("unexpected query")
        };
        assert_eq!(contract_addr, "staking");
        let answer = match from_json(msg).unwrap() {
            StakingQuery::TallyValidators {} => {
                to_json_binary(&TallyValidatorsResponse {
                    bonded_tokens: case.bonded_tokens,
                    validators: case.validators.clone(),
                })
            }
            StakingQuery::TallyDelegations { delegators } => {
                let of = |addr: &Addr| {
                    case.delegations.get(addr.as_str()).cloned()
                };
                to_json_binary(&TallyDelegationsResponse {
                    delegations: delegators
                        .iter()
                        .map(|addr| of(addr).unwrap_or_default())
                        .collect(),
                })
            }
        };
        SystemResult::Ok(ContractResult::Ok(answer.unwrap()))
    });
    deps
}

fn send(
    deps: &mut TestDeps,
    records: &[(Binary, Binary)],
) -> Result<(), String> {
    let records = records.to_vec();
    import(deps.as_mut(), ImportMsg::Records { records })
        .map(|_| ())
        .map_err(|err| err.to_string())
}

fn finish(deps: &mut TestDeps) -> Result<(), String> {
    import(deps.as_mut(), ImportMsg::Finish {})
        .map(|_| ())
        .map_err(|err| err.to_string())
}

fn run_tally(deps: &mut TestDeps, env: &Env, page: usize) -> TallyOutcome {
    loop {
        if let Some(outcome) =
            step_by(deps.as_mut(), env, VOTING_ID, page).unwrap()
        {
            return outcome;
        }
    }
}

#[test]
fn imported_votes_tally_like_the_go_module() {
    let cases = cases();
    assert!(!cases.is_empty());
    for (i, case) in cases.iter().enumerate() {
        for page in [1, 3, 50] {
            let mut deps = setup(case);
            for records in case.records.chunks(page) {
                send(&mut deps, records).unwrap();
            }
            finish(&mut deps).unwrap();

            let expected = TallyOutcome {
                passes: case.passes,
                burn_deposits: case.burn,
                result: TallyResult {
                    yes: case.result.yes_count,
                    abstain: case.result.abstain_count,
                    no: case.result.no_count,
                    no_with_veto: case.result.no_with_veto_count,
                },
            };
            let env = mock_env();
            let running = current(deps.as_ref(), &env, VOTING_ID).unwrap();
            assert_eq!(running, expected.result, "case {i}");
            let outcome = run_tally(&mut deps, &env, page);
            assert_eq!(outcome, expected, "case {i}, page {page}");
            assert!(VOTES.is_empty(&deps.storage));
        }
    }
}

#[test]
fn import_keeps_every_proposal() {
    let case = &cases()[0];
    let mut deps = setup(case);
    send(&mut deps, &case.records).unwrap();
    finish(&mut deps).unwrap();

    let mut statuses = vec![];
    for item in
        PROPOSALS.range(&deps.storage, None, None, Order::Ascending)
    {
        let (id, proposal) = item.unwrap();
        assert_eq!(proposal.title, "Title");
        let messages = load_messages(&deps.storage, id).unwrap();
        assert_eq!(messages.len(), 1);
        assert_eq!(messages[0].type_url, "/cosmos.bank.v1beta1.MsgSend");
        statuses.push((id, proposal.status));
    }
    assert_eq!(
        statuses,
        [
            (2, ProposalStatus::Passed),
            (5, ProposalStatus::DepositPeriod),
            (7, ProposalStatus::VotingPeriod),
        ]
    );
    assert_eq!(NEXT_PROPOSAL_ID.load(&deps.storage).unwrap(), 8);

    let again = send(&mut deps, &case.records).unwrap_err();
    assert!(again.contains("already finished"), "{again}");
}

/// The last record whose key starts with `prefix`.
fn last_with(case: &Case, prefix: u8) -> usize {
    let found = case.records.iter().rposition(|(key, _)| key[0] == prefix);
    found.unwrap()
}

#[test]
fn import_rejects_missing_records() {
    let case = &cases()[0];
    for (prefix, reason) in [
        (0x01, "missing from its queue"),
        (0x02, "missing from its queue"),
        (0x03, "no next proposal ID"),
        (0x04, "missing from its queue"),
        (0x10, "do not add up"),
        (0x30, "no next proposal ID or parameters"),
    ] {
        let mut deps = setup(case);
        let mut records = case.records.clone();
        records.remove(last_with(case, prefix));
        send(&mut deps, &records).unwrap();
        let err = finish(&mut deps).unwrap_err();
        assert!(err.contains(reason), "{prefix}: {err}");
    }
}

#[test]
fn import_rejects_bad_records() {
    let case = &cases()[0];
    let unknown = (Binary::from(vec![0x40]), Binary::default());
    let err = send(&mut setup(case), &[unknown]).unwrap_err();
    assert!(err.contains("unknown key"), "{err}");

    let mut swapped = case.records.clone();
    swapped.swap(0, 1);
    let err = send(&mut setup(case), &swapped).unwrap_err();
    assert!(err.contains("out of order"), "{err}");

    // A deadline that disagrees with the proposal.
    let mut moved = case.records.clone();
    let (key, _) = &mut moved[last_with(case, 0x01)];
    let mut bytes = key.to_vec();
    bytes[4] = b'9';
    *key = bytes.into();
    let err = send(&mut setup(case), &moved).unwrap_err();
    assert!(err.contains("does not match its proposal"), "{err}");

    let mut deps = setup(case);
    deps.querier.update_balance("gov", coins(1, "unibi"));
    send(&mut deps, &case.records).unwrap();
    let err = finish(&mut deps).unwrap_err();
    assert!(err.contains("less than its deposits"), "{err}");
}

#[test]
fn queue_times_match_go() {
    for (nanos, text) in [
        (0, "1970-01-01T00:00:00.000000000"),
        (951_782_400_000_000_001, "2000-02-29T00:00:00.000000001"),
        (1_798_761_599_999_999_999, "2026-12-31T23:59:59.999999999"),
        (4_107_542_400_000_000_000, "2100-03-01T00:00:00.000000000"),
    ] {
        assert_eq!(sortable_time(Timestamp::from_nanos(nanos)), text);
    }
}
