use std::collections::BTreeMap;

use nibiru_std::cw::testing::{
    mock_dependencies, mock_env, MockApi, MockQuerier, MockStorage,
};
use nibiru_std::cw::{
    from_json, to_json_binary, Binary, ContractResult, OwnedDeps, SystemResult,
    WasmQuery,
};
use nibiru_std::proto::cosmos::gov::v1 as proto;
use prost::Message;
use serde::Deserialize;

use super::*;
use crate::{msg::VoteOption, state::Vote};

fn dec(text: &str) -> Decimal256 {
    text.parse().unwrap()
}

#[test]
fn rounds_ties_to_even() {
    let tiny = |n: u128| Decimal256::new(n.into());
    let half = dec("0.5");
    assert_eq!(mul(tiny(1), half).unwrap(), tiny(0));
    assert_eq!(mul(tiny(3), half).unwrap(), tiny(2));
    assert_eq!(mul(tiny(5), half).unwrap(), tiny(2));
    assert_eq!(
        quo(dec("2"), dec("3")).unwrap(),
        dec("0.666666666666666667")
    );
    assert!(quo(half, Decimal256::zero()).is_err());
}

/// One validator with 100 shares and `tokens` tokens. Every voter holds 10.
fn answer(query: &WasmQuery, tokens: u128) -> StdResult<nibiru_std::cw::Binary> {
    let WasmQuery::Smart { msg, .. } = query else {
        panic!("unexpected query")
    };
    let operator =
        bech32::encode("nibivaloper", [9u8; 20].to_base32(), Variant::Bech32)
            .unwrap();
    match nibiru_std::cw::from_json(msg)? {
        StakingQuery::TallyValidators {} => {
            to_json_binary(&TallyValidatorsResponse {
                bonded_tokens: tokens.into(),
                validators: vec![TallyValidator {
                    operator,
                    tokens: tokens.into(),
                    shares: dec("100"),
                }],
            })
        }
        StakingQuery::TallyDelegations { delegators } => {
            to_json_binary(&TallyDelegationsResponse {
                delegations: delegators
                    .iter()
                    .map(|_| vec![(operator.clone(), dec("10"))])
                    .collect(),
            })
        }
    }
}

#[test]
fn counting_restarts_at_a_new_height_and_deletion_does_not() {
    let mut deps = mock_dependencies();
    STAKING
        .save(&mut deps.storage, &Addr::unchecked("staking"))
        .unwrap();
    PARAMS
        .save(
            &mut deps.storage,
            &Params {
                min_deposit: vec![],
                max_deposit_period_nanos: 1u64.into(),
                voting_period_nanos: 1u64.into(),
                quorum: "0.3".into(),
                threshold: "0.5".into(),
                veto_threshold: "0.334".into(),
                min_initial_deposit_ratio: "0".into(),
                burn_vote_quorum: false,
                burn_proposal_deposit_prevote: false,
                burn_vote_veto: true,
            },
        )
        .unwrap();
    for voter in ["a", "b", "c", "d"] {
        let vote = Vote {
            options: vec![WeightedVoteOption {
                option: VoteOption::Yes,
                weight: "1".into(),
            }],
            metadata: String::new(),
        };
        // Votes on another proposal must neither count nor disappear.
        for id in [1, 2] {
            let voter = Addr::unchecked(voter);
            VOTES.save(&mut deps.storage, (id, &voter), &vote).unwrap();
        }
    }

    let mut env = mock_env();
    let stake = |deps: &mut nibiru_std::cw::OwnedDeps<_, _, _>, tokens| {
        let deps: &mut nibiru_std::cw::testing::MockQuerier = &mut deps.querier;
        deps.update_wasm(move |query| {
            SystemResult::Ok(ContractResult::Ok(answer(query, tokens).unwrap()))
        });
    };
    stake(&mut deps, 100);
    assert_eq!(step_by(deps.as_mut(), &env, 1, 3).unwrap(), None);

    // The stake doubles and the next page runs in a later block.
    stake(&mut deps, 200);
    env.block.height += 1;
    assert_eq!(step_by(deps.as_mut(), &env, 1, 3).unwrap(), None);
    assert_eq!(step_by(deps.as_mut(), &env, 1, 3).unwrap(), None);

    // All votes are counted, so a new height no longer matters.
    env.block.height += 1;
    assert_eq!(step_by(deps.as_mut(), &env, 1, 3).unwrap(), None);
    let outcome = step_by(deps.as_mut(), &env, 1, 3).unwrap().unwrap();
    assert!(outcome.passes);
    assert_eq!(outcome.result.yes, Uint256::from(80u8));
    assert!(VOTES.prefix(1).is_empty(&deps.storage));
    assert_eq!(
        VOTES
            .prefix(2)
            .keys(&deps.storage, None, None, Order::Ascending)
            .count(),
        4
    );
    assert!(TALLIES.is_empty(&deps.storage));
}

/// A store written by the Go module, and its tally. See `testdata/parity`.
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

const VOTING_ID: u64 = 7;

/// Loads the votes and parameters, which are all that a tally reads.
fn setup(case: &Case) -> OwnedDeps<MockStorage, MockApi, MockQuerier> {
    let mut deps = mock_dependencies();
    STAKING
        .save(&mut deps.storage, &Addr::unchecked("staking"))
        .unwrap();
    for (key, value) in &case.records {
        match key[0] {
            0x20 => {
                let go = proto::Vote::decode(value.as_slice()).unwrap();
                assert_eq!(go.proposal_id, VOTING_ID);
                let option =
                    |go: proto::WeightedVoteOption| WeightedVoteOption {
                        option: match go.option {
                            1 => VoteOption::Yes,
                            2 => VoteOption::Abstain,
                            3 => VoteOption::No,
                            4 => VoteOption::NoWithVeto,
                            other => panic!("vote option {other}"),
                        },
                        weight: go.weight,
                    };
                let vote = Vote {
                    options: go.options.into_iter().map(option).collect(),
                    metadata: go.metadata,
                };
                let voter = Addr::unchecked(go.voter);
                VOTES
                    .save(&mut deps.storage, (VOTING_ID, &voter), &vote)
                    .unwrap();
            }
            0x30 => {
                let go = proto::Params::decode(value.as_slice()).unwrap();
                let params = Params {
                    min_deposit: vec![],
                    max_deposit_period_nanos: 1u64.into(),
                    voting_period_nanos: 1u64.into(),
                    quorum: go.quorum,
                    threshold: go.threshold,
                    veto_threshold: go.veto_threshold,
                    min_initial_deposit_ratio: go.min_initial_deposit_ratio,
                    burn_vote_quorum: go.burn_vote_quorum,
                    burn_proposal_deposit_prevote: false,
                    burn_vote_veto: go.burn_vote_veto,
                };
                PARAMS.save(&mut deps.storage, &params).unwrap();
            }
            _ => {}
        }
    }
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
                let of =
                    |addr: &Addr| case.delegations.get(addr.as_str()).cloned();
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

#[test]
fn matches_the_go_module_on_random_votes() {
    let text = match std::env::var("X_GOV_PARITY") {
        Ok(path) => std::fs::read_to_string(path).unwrap(),
        Err(_) => include_str!("../testdata/parity.json").to_owned(),
    };
    let cases: Vec<Case> = serde_json::from_str(&text).unwrap();
    assert!(!cases.is_empty());
    for (i, case) in cases.iter().enumerate() {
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
        for page in [1, 3, 50] {
            let mut deps = setup(case);
            let running = current(deps.as_ref(), &env, VOTING_ID).unwrap();
            assert_eq!(running, expected.result, "case {i}");
            let outcome = loop {
                let step = step_by(deps.as_mut(), &env, VOTING_ID, page);
                if let Some(outcome) = step.unwrap() {
                    break outcome;
                }
            };
            assert_eq!(outcome, expected, "case {i}, page {page}");
            assert!(VOTES.is_empty(&deps.storage));
        }
    }
}

#[test]
fn validator_weights_are_compact_between_pages() {
    let mut deps = mock_dependencies();
    deps.querier.update_wasm(|query| {
        SystemResult::Ok(ContractResult::Ok(answer(query, 100).unwrap()))
    });
    let staking = Addr::unchecked("staking");
    let mut tally = Tally::start(&deps.as_ref().querier, &staking, 1).unwrap();
    let voter = tally.validators[0].account.clone();
    let vote = Vote {
        options: vec![
            WeightedVoteOption {
                option: VoteOption::Yes,
                weight: "+.5".into(),
            },
            WeightedVoteOption {
                option: VoteOption::No,
                weight: "0000.500".into(),
            },
        ],
        metadata: String::new(),
    };
    for account in [&voter, &Addr::unchecked("z")] {
        VOTES.save(&mut deps.storage, (1, account), &vote).unwrap();
    }
    assert!(!tally.count(deps.as_ref(), &staking, 1, 1).unwrap());
    let saved = &tally.validators[0].vote;
    assert_eq!(saved.len(), 2);
    assert!(saved.iter().all(|option| option.weight == "0.5"));
    assert_eq!(VOTES.load(&deps.storage, (1, &voter)).unwrap(), vote);
}

#[test]
fn positive_weights_match_sdk_legacy_dec() {
    // LegacyNewDecFromStr in cosmossdk.io/math v1.5.3.
    for (text, expected) in [
        ("--1", "1"),
        ("--0.5", "0.5"),
        ("--.5", "0.5"),
        ("+.5", "0.5"),
        ("+0.5", "0.5"),
        ("000.500", "0.5"),
        ("0.000000000000000001", "0.000000000000000001"),
    ] {
        assert_eq!(parse_dec(text).unwrap(), dec(expected), "{text}");
    }
    for text in [
        "++1",
        "0.+5",
        ".5",
        "1.",
        "1.0.0",
        "---1",
        "--+1",
        "0.0000000000000000001",
    ] {
        assert!(parse_dec(text).is_err(), "{text}");
    }
}
