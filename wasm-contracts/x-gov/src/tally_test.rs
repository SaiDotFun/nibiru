use nibiru_std::cw::testing::{mock_dependencies, mock_env};
use nibiru_std::cw::{to_json_binary, ContractResult, SystemResult, WasmQuery};

use super::*;
use crate::{
    msg::VoteOption,
    state::{Config, Vote},
};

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
    CONFIG
        .save(
            &mut deps.storage,
            &Config {
                gov_account: Addr::unchecked("gov"),
                staking: Addr::unchecked("staking"),
                max_metadata_len: 255,
                execution_gas_limit: 1,
            },
        )
        .unwrap();
    PARAMS
        .save(
            &mut deps.storage,
            &Params {
                min_deposit: vec![],
                max_deposit_period_ns: 1u64.into(),
                voting_period_ns: 1u64.into(),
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
