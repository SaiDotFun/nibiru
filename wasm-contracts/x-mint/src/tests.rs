use super::*;
use bech32::ToBase32;
use nibiru_std::cw::{
    coins, from_json,
    testing::{mock_env, mock_info, MockApi, MockQuerier, MockStorage},
    ContractResult, OwnedDeps, SystemResult,
};

fn mock_dependencies(
) -> OwnedDeps<MockStorage, MockApi, MockQuerier<HostQuery>, HostQuery> {
    let mut deps = OwnedDeps {
        storage: MockStorage::default(),
        api: MockApi::default(),
        querier: MockQuerier::new(&[]).with_custom_handler(|query| {
            SystemResult::Ok(ContractResult::Ok(
                match query {
                    HostQuery::ChainParams { sender } => {
                        to_json_binary(&(sender == "admin"))
                    }
                }
                .unwrap(),
            ))
        }),
        custom_query_type: Default::default(),
    };
    INFLATION_ACCOUNT
        .save(&mut deps.storage, &inflation_account())
        .unwrap();
    deps.querier.update_ext_raw(|module, key| {
        assert_eq!(module, nibiru_std::ext_raw::Module::Bank);
        if key == b"\x00unibi" {
            return Ok(Some(Binary::from(b"36000")));
        }
        assert_eq!(key, [b"\x02\x14".as_slice(), &[8; 20], b"unibi"].concat());
        Ok(Some(Binary::from(b"7")))
    });
    deps
}

fn inflation_account() -> String {
    bech32::encode("nibi", [8u8; 20].to_base32(), Variant::Bech32).unwrap()
}

#[test]
fn missing_balance_is_zero_but_invalid_data_stops_issuance() {
    let mut deps = mock_dependencies();
    deps.querier.update_ext_raw(|_, _| Ok(None));
    assert!(state()
        .after_epoch_end(deps.as_mut(), DAY, 1u64.into())
        .is_ok());
    deps.querier
        .update_ext_raw(|_, _| Ok(Some(Binary::from(b"bad"))));
    assert!(state()
        .after_epoch_end(deps.as_mut(), DAY, 2u64.into())
        .is_err());
}

fn adapter() -> String {
    bech32::encode("nibi", [7u8; 20].to_base32(), Variant::Bech32).unwrap()
}

fn state() -> State {
    State {
        period: 0u64.into(),
        skipped_epochs: 0u64.into(),
        params: Params {
            inflation_enabled: true,
            has_inflation_started: true,
            epochs_per_period: 30u64.into(),
            periods_per_year: 12u64.into(),
            max_period: 96u64.into(),
            polynomial_factors: [
                "-0.000147085524",
                "0.074291982762",
                "-18.867415611180",
                "3128.641926954698",
                "-334834.740631598223",
                "17827464.906540066004",
            ]
            .map(str::to_owned)
            .to_vec(),
            inflation_distribution: Distribution {
                staking_rewards: "0.281250".into(),
                strategic_reserves: "0.363925".into(),
                community_pool: "0.354825".into(),
            },
        },
    }
}

#[test]
fn default_curve_matches_go_provision_and_allocations() {
    let mut state = state();
    // x/mint.CalculateEpochMintProvision and keeper.GetProportions with DefaultParams.
    for (period, provision, minted, staking, community) in [
        (
            0,
            "594248830218.002200133333333333",
            "594248830218",
            "167132483498",
            "210854341182",
        ),
        (
            1,
            "583191333818.823617900000000000",
            "583191333818",
            "164022562636",
            "206930865021",
        ),
        (
            12,
            "474295782707.856322133333333333",
            "474295782707",
            "133395688886",
            "168292001099",
        ),
        (
            95,
            "99690538652.969017300000000000",
            "99690538652",
            "28037963995",
            "35372695377",
        ),
    ] {
        state.period = Uint64::new(period);
        let mut deps = mock_dependencies();
        let response = state
            .after_epoch_end(deps.as_mut(), DAY, 1u64.into())
            .unwrap();
        let minted: Uint256 = minted.parse().unwrap();
        let staking: Uint256 = staking.parse().unwrap();
        let community: Uint256 = community.parse().unwrap();
        let reserve = minted + Uint256::from(7u32) - staking - community;
        let messages = response
            .messages
            .into_iter()
            .map(|sub| sub.msg)
            .collect::<Vec<_>>();
        assert_eq!(
            messages,
            [
                HostMsg::MintModule { amount: minted },
                HostMsg::FundStaking { amount: staking },
                HostMsg::FundCommunity { amount: community },
                HostMsg::FundReserve { amount: reserve },
                HostMsg::InflationEvent {
                    epoch_number: 1u64.into(),
                    provision: provision.into(),
                    amount: minted,
                    staking_rewards: staking,
                    community_pool: community,
                    strategic_reserve: reserve,
                }
            ]
            .map(CosmosMsg::Custom)
        );
    }
    let mut deps = mock_dependencies();
    state.period = 96u64.into();
    assert!(state
        .after_epoch_end(deps.as_mut(), DAY, 1u64.into())
        .unwrap()
        .messages
        .is_empty());
    state.period = 0u64.into();
    state.params.polynomial_factors = vec!["-0.1".into()];
    let mut deps = mock_dependencies();
    assert!(state
        .after_epoch_end(deps.as_mut(), DAY, 2u64.into())
        .unwrap()
        .messages
        .is_empty());
    state.params.polynomial_factors = vec!["0.000015".into()];
    let mut deps = mock_dependencies();
    let response = state
        .after_epoch_end(deps.as_mut(), DAY, 30u64.into())
        .unwrap();
    assert_eq!(response.messages.len(), 1);
    assert!(
        matches!(response.messages[0].msg, CosmosMsg::Custom(HostMsg::InflationEvent{amount,..}) if amount.is_zero())
    );
    assert_eq!(state.period.u64(), 1);
}

#[test]
fn enabled_default_schedule_matches_go_through_expiry() {
    let mut deps = mock_dependencies();
    let mut state = state();
    let mut minted = Uint256::zero();
    let mut staking = Uint256::zero();
    let mut community = Uint256::zero();
    let mut reserve = Uint256::zero();
    for day in 1..=2880u64 {
        let first = state
            .settle(deps.as_mut(), day.into(), Some((day, 3001)))
            .unwrap();
        let close = state
            .after_epoch_end(deps.as_mut(), DAY, day.into())
            .unwrap();
        assert_eq!(state.period.u64(), day / 30, "day {day}");
        for message in first.messages.into_iter().chain(close.messages) {
            match message.msg {
                CosmosMsg::Custom(HostMsg::MintModule { amount }) => {
                    minted += amount
                }
                CosmosMsg::Custom(HostMsg::FundStaking { amount }) => {
                    staking += amount
                }
                CosmosMsg::Custom(HostMsg::FundCommunity { amount }) => {
                    community += amount
                }
                CosmosMsg::Custom(HostMsg::FundReserve { amount }) => {
                    // The mock supplies seven pre-existing unibi on every call.
                    reserve += amount - Uint256::from(7u32);
                }
                CosmosMsg::Custom(HostMsg::InflationEvent { .. }) => {}
                other => panic!("unexpected mint message: {other:?}"),
            }
        }
        assert_eq!(minted, staking + community + reserve, "day {day}");
    }
    // Go CalculateEpochMintProvision, truncated before splitting each day.
    assert_eq!(minted, Uint256::from(800_000_000_040_210u64));
    assert_eq!(staking, Uint256::from(225_000_000_009_900u64));
    assert_eq!(community, Uint256::from(283_860_000_012_780u64));
    assert_eq!(reserve, Uint256::from(291_140_000_017_530u64));
    assert!(state
        .after_epoch_end(deps.as_mut(), DAY, 2881u64.into())
        .unwrap()
        .messages
        .is_empty());
    assert_eq!(state.period.u64(), 96);
}

#[test]
fn supply_queries_match_fixed_snapshot() {
    let mut deps = mock_dependencies();
    let mut state = state();
    state.params.polynomial_factors = vec!["0.00003".into()];
    STATE.save(deps.as_mut().storage, &state).unwrap();
    for supply in [None, Some(Uint256::from(36000u32))] {
        for (msg, value) in [
            (
                QueryMsg::CirculatingSupply { supply },
                "36000.000000000000000000",
            ),
            (QueryMsg::InflationRate { supply }, "1.000000000000000000"),
        ] {
            assert_eq!(
                query(deps.as_ref(), mock_env(), msg).unwrap(),
                to_json_binary(value).unwrap()
            );
        }
    }
    assert_eq!(
        query(
            deps.as_ref(),
            mock_env(),
            QueryMsg::InflationRate {
                supply: Some(Uint256::zero())
            }
        )
        .unwrap(),
        to_json_binary("0.000000000000000000").unwrap()
    );
}

#[test]
fn decimal_rounding_matches_legacy_half_even() {
    let half = LegacyDec::parse("0.5").unwrap();
    for (value, rounded) in [
        ("0.000000000000000001", "0.000000000000000000"),
        ("0.000000000000000003", "0.000000000000000002"),
        ("-0.000000000000000003", "-0.000000000000000002"),
    ] {
        let value = LegacyDec::parse(value).unwrap();
        assert_eq!(value.mul(half).unwrap().format(), rounded);
        assert_eq!(value.quo(LegacyDec::integer(2)).unwrap().format(), rounded);
    }
}

#[test]
fn disabled_epochs_match_go_counter_transitions() {
    // Each close starts without a cursor, as on the first call after activation.
    let mut state = state();
    state.params.inflation_enabled = false;
    state.params.has_inflation_started = false;
    state
        .after_epoch_end(mock_dependencies().as_mut(), "week", 70u64.into())
        .unwrap();
    assert!(state.skipped_epochs.is_zero());

    state
        .after_epoch_end(mock_dependencies().as_mut(), DAY, 10u64.into())
        .unwrap();
    assert_eq!(state.skipped_epochs.u64(), 10);
    state.params.has_inflation_started = true;
    state
        .after_epoch_end(mock_dependencies().as_mut(), DAY, 11u64.into())
        .unwrap();
    assert_eq!(state.skipped_epochs.u64(), 11);

    state.params.inflation_enabled = true;
    let result = state
        .after_epoch_end(mock_dependencies().as_mut(), DAY, 41u64.into())
        .unwrap();
    assert!(
        matches!(result.messages.last().unwrap().msg, CosmosMsg::Custom(HostMsg::InflationEvent {epoch_number,..}) if epoch_number.u64()==30)
    );
    assert_eq!(state.period.u64(), 1);
}

#[test]
fn chain_params_messages_edit_and_query_state() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    initial.params.inflation_enabled = false;
    initial.params.has_inflation_started = false;
    let adapter = adapter();
    instantiate(
        deps.as_mut(),
        mock_env(),
        mock_info("creator", &[]),
        InstantiateMsg {
            inflation_account: inflation_account(),
            adapter: adapter.clone(),
            state: initial,
        },
    )
    .unwrap();

    execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        ExecuteMsg::ToggleInflation { enabled: true },
    )
    .unwrap();
    let result = execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        ExecuteMsg::EditParams(ParamsUpdate {
            max_period: Some(0u64.into()),
            periods_per_year: None,
            epochs_per_period: None,
            inflation_distribution: None,
            polynomial_factors: None,
        }),
    );
    assert!(result.is_ok());
    let saved: State =
        from_json(query(deps.as_ref(), mock_env(), QueryMsg::State {}).unwrap())
            .unwrap();
    assert!(saved.params.inflation_enabled);
    assert!(saved.params.has_inflation_started);
    assert!(saved.params.max_period.is_zero());
    let provision: String = from_json(
        query(deps.as_ref(), mock_env(), QueryMsg::EpochMintProvision {})
            .unwrap(),
    )
    .unwrap();
    assert_eq!(provision, "0.000000000000000000");
}

#[test]
fn epoch_requires_adapter_and_emits_pre_transition_provision() {
    let mut deps = mock_dependencies();
    let adapter = adapter();
    instantiate(
        deps.as_mut(),
        mock_env(),
        mock_info("creator", &[]),
        InstantiateMsg {
            inflation_account: inflation_account(),
            adapter: adapter.clone(),
            state: state(),
        },
    )
    .unwrap();

    let callback = ExecuteMsg::AfterEpochEnd {
        epoch_identifier: DAY.into(),
        epoch_number: 30u64.into(),
    };
    assert!(execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        callback.clone()
    )
    .is_err());
    let response = execute(
        deps.as_mut(),
        mock_env(),
        mock_info(&adapter, &[]),
        callback,
    )
    .unwrap();
    assert!(
        matches!(&response.messages.last().unwrap().msg, CosmosMsg::Custom(HostMsg::InflationEvent {provision,..}) if provision=="594248830218.002200133333333333")
    );
    assert_eq!(STATE.load(deps.as_ref().storage).unwrap().period.u64(), 1);
}

#[test]
fn rejects_invalid_adapter_or_bootstrap_funds() {
    let mut deps = mock_dependencies();
    let contract =
        bech32::encode("nibi", [8u8; 32].to_base32(), Variant::Bech32).unwrap();
    for (address, funds) in [
        (adapter(), coins(1, "unibi")),
        (adapter().to_ascii_uppercase(), vec![]),
        (contract, vec![]),
        ("nibi1invalid".into(), vec![]),
    ] {
        assert!(instantiate(
            deps.as_mut(),
            mock_env(),
            mock_info("creator", &funds),
            InstantiateMsg {
                inflation_account: inflation_account(),
                adapter: address,
                state: state()
            },
        )
        .is_err());
    }
    assert!(!STATE.exists(deps.as_ref().storage));
}

#[test]
fn rejects_unauthorized_mutations_and_execute_funds() {
    let mut deps = mock_dependencies();
    let adapter = adapter();
    let initial = state();
    instantiate(
        deps.as_mut(),
        mock_env(),
        mock_info("creator", &[]),
        InstantiateMsg {
            inflation_account: inflation_account(),
            adapter: adapter.clone(),
            state: initial.clone(),
        },
    )
    .unwrap();

    for (sender, funds) in [
        ("creator", vec![]),
        ("external-user", vec![]),
        (adapter.as_str(), vec![]),
        ("admin", coins(1, "unibi")),
    ] {
        assert!(execute(
            deps.as_mut(),
            mock_env(),
            mock_info(sender, &funds),
            ExecuteMsg::ToggleInflation { enabled: false },
        )
        .is_err());
    }
    let saved: State =
        from_json(query(deps.as_ref(), mock_env(), QueryMsg::State {}).unwrap())
            .unwrap();
    assert_eq!(saved, initial);
}

#[test]
fn invalid_edits_leave_state_unchanged() {
    let mut deps = mock_dependencies();
    let initial = state();
    STATE.save(deps.as_mut().storage, &initial).unwrap();
    for payload in [
        r#"{"edit_params":{"polynomial_factors":[]}}"#,
        r#"{"edit_params":{"polynomial_factors":["1"]}}"#,
        r#"{"edit_params":{"polynomial_factors":["0.0000000000000000001","0","0","0","0","0"]}}"#,
        r#"{"edit_params":{"epochs_per_period":"0"}}"#,
        r#"{"edit_params":{"periods_per_year":"0"}}"#,
        r#"{"edit_params":{"inflation_distribution":{"staking_rewards":"1","community_pool":"1","strategic_reserves":"0"}}}"#,
        r#"{"edit_params":{"inflation_distribution":{"staking_rewards":"1","community_pool":"1","strategic_reserves":"-1"}}}"#,
    ] {
        assert!(execute(
            deps.as_mut(),
            mock_env(),
            mock_info("admin", &[]),
            from_json(payload).unwrap(),
        )
        .is_err());
        assert_eq!(STATE.load(deps.as_ref().storage).unwrap(), initial);
    }
}

fn callback(
    deps: DepsMut<HostQuery>,
    msg: ExecuteMsg,
) -> StdResult<Response<HostMsg>> {
    execute(deps, mock_env(), mock_info(&adapter(), &[]), msg)
}

fn harvest(epoch: u64, elapsed: u64, duration: u64) -> ExecuteMsg {
    ExecuteMsg::Harvest {
        epoch_number: epoch.into(),
        elapsed_nanos: elapsed.into(),
        duration_nanos: duration.into(),
    }
}

#[test]
fn harvest_rounds_each_bucket_cumulatively_and_closes_once() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    // Ten unibi daily, split into two staking, three community and five reserve.
    initial.params.polynomial_factors = vec!["0.000300".into()];
    STATE.save(deps.as_mut().storage, &initial).unwrap();
    ADAPTER.save(deps.as_mut().storage, &adapter()).unwrap();
    let close = ExecuteMsg::AfterEpochEnd {
        epoch_identifier: DAY.into(),
        epoch_number: 30u64.into(),
    };
    assert!(execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        harvest(30, 1, 3)
    )
    .is_err());
    for (msg, staking, community, reserve) in [
        (harvest(30, 1, 3), 0u64, 1u64, 1u64),
        (harvest(30, 2, 3), 1, 1, 2),
        (close, 1, 1, 2),
    ] {
        assert_eq!(STATE.load(&deps.storage).unwrap().period.u64(), 0);
        let result = callback(deps.as_mut(), msg.clone()).unwrap();
        assert_eq!(
            result.messages[..4]
                .iter()
                .map(|m| m.msg.clone())
                .collect::<Vec<_>>(),
            [
                HostMsg::MintModule {
                    amount: (staking + community + reserve).into()
                },
                HostMsg::FundStaking {
                    amount: staking.into()
                },
                HostMsg::FundCommunity {
                    amount: community.into()
                },
                HostMsg::FundReserve {
                    amount: (reserve + 7).into()
                },
            ]
            .map(CosmosMsg::Custom)
        );
        assert!(callback(deps.as_mut(), msg).unwrap().messages.is_empty());
    }
    assert_eq!(STATE.load(&deps.storage).unwrap().period.u64(), 1);
}

#[test]
fn disabled_harvest_advances_time_without_skipping_a_day() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    initial.params.inflation_enabled = false;
    initial.params.polynomial_factors = vec!["0.000300".into()];
    STATE.save(deps.as_mut().storage, &initial).unwrap();
    ADAPTER.save(deps.as_mut().storage, &adapter()).unwrap();
    assert!(callback(deps.as_mut(), harvest(2, 2, 4))
        .unwrap()
        .messages
        .is_empty());
    for invalid in [
        harvest(1, 3, 4),
        harvest(2, 1, 4),
        harvest(2, 3, 5),
        harvest(2, 4, 4),
        harvest(2, 0, 0),
    ] {
        assert!(callback(deps.as_mut(), invalid).is_err());
    }
    assert_eq!(STATE.load(&deps.storage).unwrap(), initial);
    execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        ExecuteMsg::ToggleInflation { enabled: true },
    )
    .unwrap();
    let result = callback(
        deps.as_mut(),
        ExecuteMsg::AfterEpochEnd {
            epoch_identifier: DAY.into(),
            epoch_number: 2u64.into(),
        },
    )
    .unwrap();
    assert_eq!(
        result.messages[0].msg,
        CosmosMsg::Custom(HostMsg::MintModule {
            amount: 6u64.into()
        })
    );
}

#[test]
fn new_epoch_closes_unsettled_days_and_edits_apply_next_day() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    initial.params.polynomial_factors = vec!["0.000300".into()];
    STATE.save(deps.as_mut().storage, &initial).unwrap();
    ADAPTER.save(deps.as_mut().storage, &adapter()).unwrap();

    // A first half pays 1 + 1 + 2 unibi. After two missed day-ends the
    // next call also pays the rest of day 1 and all of day 2.
    for (day, amount) in [(1, 4u64), (3, 6 + 10 + 4)] {
        let first = callback(deps.as_mut(), harvest(day, 1, 2)).unwrap();
        assert_eq!(
            first.messages[0].msg,
            CosmosMsg::Custom(HostMsg::MintModule {
                amount: amount.into()
            })
        );
    }
    assert_eq!(STATE.load(&deps.storage).unwrap().period.u64(), 0);
    execute(
        deps.as_mut(),
        mock_env(),
        mock_info("admin", &[]),
        from_json(r#"{"edit_params":{"polynomial_factors":["0","0","0","0","0","0.000600"]}}"#).unwrap(),
    ).unwrap();
    // Complete the original ten before switching to twenty tomorrow.
    let last = callback(
        deps.as_mut(),
        ExecuteMsg::AfterEpochEnd {
            epoch_identifier: DAY.into(),
            epoch_number: 3u64.into(),
        },
    )
    .unwrap();
    assert_eq!(
        last.messages[0].msg,
        CosmosMsg::Custom(HostMsg::MintModule {
            amount: 6u64.into()
        })
    );

    let next = callback(deps.as_mut(), harvest(4, 1, 2)).unwrap();
    assert_eq!(
        next.messages[0].msg,
        CosmosMsg::Custom(HostMsg::MintModule {
            amount: 9u64.into()
        })
    );
}

#[test]
fn partial_final_day_issues_its_rest_once_after_failed_close() {
    for pause in [true, false] {
        let mut deps = mock_dependencies();
        let mut initial = state();
        initial.params.max_period = 1u64.into();
        initial.params.polynomial_factors = vec!["0.003000".into()];
        initial.params.inflation_distribution = Distribution {
            staking_rewards: "0.3".into(),
            community_pool: "0.3".into(),
            strategic_reserves: "0.4".into(),
        };
        STATE.save(deps.as_mut().storage, &initial).unwrap();
        ADAPTER.save(deps.as_mut().storage, &adapter()).unwrap();
        let first = callback(deps.as_mut(), harvest(30, 1, 2)).unwrap();
        assert_eq!(
            first.messages[0].msg,
            CosmosMsg::Custom(HostMsg::MintModule {
                amount: 50u64.into()
            })
        );
        if pause {
            for enabled in [false, true] {
                execute(
                    deps.as_mut(),
                    mock_env(),
                    mock_info("admin", &[]),
                    ExecuteMsg::ToggleInflation { enabled },
                )
                .unwrap();
                if !enabled {
                    assert!(callback(
                        deps.as_mut(),
                        ExecuteMsg::AfterEpochEnd {
                            epoch_identifier: DAY.into(),
                            epoch_number: 30u64.into()
                        }
                    )
                    .unwrap()
                    .messages
                    .is_empty());
                }
            }
        }
        // A paused close drops the rest. After a failed close the next call
        // pays it, and the expired schedule pays nothing for day 31.
        let next = callback(deps.as_mut(), harvest(31, 1, 2)).unwrap();
        if pause {
            assert!(next.messages.is_empty());
        } else {
            assert_eq!(
                next.messages[0].msg,
                CosmosMsg::Custom(HostMsg::MintModule {
                    amount: 50u64.into()
                })
            );
        }
        assert!(callback(deps.as_mut(), harvest(31, 1, 2))
            .unwrap()
            .messages
            .is_empty());
        let stored = STATE.load(&deps.storage).unwrap();
        assert_eq!(stored.period.u64(), 1);
        assert_eq!(stored.skipped_epochs.u64(), 0);
    }
}

#[test]
fn period_33_matches_mainnet_day_and_prorates_two_real_headers() {
    // cataclysm-1 day 1140 began at height 52,947,253. Sample heights
    // 52,988,400 and 52,992,000 using their offsets from that timestamp.
    let mut deps = mock_dependencies();
    let mut policy = state();
    policy.period = 33u64.into();
    policy.skipped_epochs = 144u64.into();
    let mut total = Uint256::zero();
    for (sample, expected) in [
        (Some((39_112_267_432_638, 86_400_000_000_000)), None),
        (
            Some((42_525_958_816_956, 86_400_000_000_000)),
            Some(12_629_234_936u64),
        ),
        (None, None),
    ] {
        let response = policy
            .settle(deps.as_mut(), 1140u64.into(), sample)
            .unwrap();
        let CosmosMsg::Custom(HostMsg::MintModule { amount }) =
            response.messages[0].msg
        else {
            panic!("missing mint")
        };
        if let Some(expected) = expected {
            assert_eq!(amount, Uint256::from(expected));
        }
        total += amount;
    }
    // The preceding day's inflation event in block 52,947,253.
    assert_eq!(total, Uint256::from(319_643_979_401u64));
}

#[test]
fn toggle_at_payment_applies_to_the_whole_unsettled_interval() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    // 300 unibi daily split into 102, 96 and 102.
    initial.params.polynomial_factors = vec!["0.009000".into()];
    initial.params.inflation_distribution = Distribution {
        staking_rewards: "0.34".into(),
        community_pool: "0.32".into(),
        strategic_reserves: "0.34".into(),
    };
    STATE.save(deps.as_mut().storage, &initial).unwrap();
    ADAPTER.save(deps.as_mut().storage, &adapter()).unwrap();
    for (enabled, elapsed) in [(false, 1), (true, 2)] {
        execute(
            deps.as_mut(),
            mock_env(),
            mock_info("admin", &[]),
            ExecuteMsg::ToggleInflation { enabled },
        )
        .unwrap();
        let result = callback(deps.as_mut(), harvest(1, elapsed, 3)).unwrap();
        if enabled {
            assert_eq!(
                result.messages[0].msg,
                CosmosMsg::Custom(HostMsg::MintModule {
                    amount: 100u64.into()
                })
            );
        } else {
            assert!(result.messages.is_empty());
        }
    }
}

// Sums the transfers of one response, less the seven unibi the mock
// inflation account holds on every call.
fn transfers(response: &Response<HostMsg>) -> [Uint256; 4] {
    let mut sums = [Uint256::zero(); 4];
    for message in &response.messages {
        match &message.msg {
            CosmosMsg::Custom(HostMsg::MintModule { amount }) => {
                sums[0] += *amount
            }
            CosmosMsg::Custom(HostMsg::FundStaking { amount }) => {
                sums[1] += *amount
            }
            CosmosMsg::Custom(HostMsg::FundCommunity { amount }) => {
                sums[2] += *amount
            }
            CosmosMsg::Custom(HostMsg::FundReserve { amount }) => {
                sums[3] += *amount - Uint256::from(7u32)
            }
            CosmosMsg::Custom(HostMsg::InflationEvent { .. }) => {}
            other => panic!("unexpected mint message: {other:?}"),
        }
    }
    sums
}

#[test]
fn failed_harvests_and_closes_keep_the_full_schedule_totals() {
    // A failed call reverts all of its writes, the same as skipping it.
    let fails = |day: u64, call: u64| {
        (1000..=1008).contains(&day)
            || day % 97 == 0
            || (call == 0 && day % 11 == 0)
            || (call > 0 && (day * 7 + call) % 5 == 0)
    };
    let mut deps = mock_dependencies();
    let mut state = state();
    let mut sums = [Uint256::zero(); 4];
    for day in 1..=2881u64 {
        // Four harvests at fifths of the day, then the close (call 0).
        for call in [1, 2, 3, 4, 0] {
            if fails(day, call) {
                continue;
            }
            let sample = (call > 0).then_some((call, 5));
            let response =
                state.settle(deps.as_mut(), day.into(), sample).unwrap();
            for (sum, part) in sums.iter_mut().zip(transfers(&response)) {
                *sum += part;
            }
        }
    }
    let [minted, staking, community, reserve] = sums;
    assert_eq!(minted, staking + community + reserve);
    // The same totals as closing all 2,880 days without failures.
    assert_eq!(minted, Uint256::from(800_000_000_040_210u64));
    assert_eq!(staking, Uint256::from(225_000_000_009_900u64));
    assert_eq!(community, Uint256::from(283_860_000_012_780u64));
    assert_eq!(reserve, Uint256::from(291_140_000_017_530u64));
    assert_eq!(state.period.u64(), 96);
    assert!(state.skipped_epochs.is_zero());
}

#[test]
fn late_closes_mint_once_and_resume_after_the_bound() {
    let mut deps = mock_dependencies();
    let mut state = state();
    // Ten unibi daily, split into two staking, three community and five reserve.
    state.params.polynomial_factors = vec!["0.000300".into()];
    state.settle(deps.as_mut(), 1u64.into(), Some((1, 2))).unwrap();
    // Day 1 did not close. Day 2 pays its rest and its own first half.
    let response =
        state.settle(deps.as_mut(), 2u64.into(), Some((1, 2))).unwrap();
    let event = |epoch: u64, s: u64, c: u64, r: u64, swept: u64| {
        CosmosMsg::Custom(HostMsg::InflationEvent {
            epoch_number: epoch.into(),
            provision: "10.000000000000000000".into(),
            amount: (s + c + r).into(),
            staking_rewards: s.into(),
            community_pool: c.into(),
            strategic_reserve: (r + swept).into(),
        })
    };
    assert_eq!(
        response.messages.iter().map(|m| m.msg.clone()).collect::<Vec<_>>(),
        [
            CosmosMsg::Custom(HostMsg::MintModule {
                amount: 10u64.into()
            }),
            CosmosMsg::Custom(HostMsg::FundStaking {
                amount: 2u64.into()
            }),
            CosmosMsg::Custom(HostMsg::FundCommunity {
                amount: 3u64.into()
            }),
            CosmosMsg::Custom(HostMsg::FundReserve {
                amount: (5 + 7u64).into()
            }),
            // Only the first payment reports the swept seven unibi.
            event(1, 1, 2, 3, 7),
            event(2, 1, 1, 2, 0),
        ]
    );
    assert_eq!(state.period.u64(), 0);

    // Days 2 to 11 miss their closes. One call closes at most seven.
    let response = state.settle(deps.as_mut(), 12u64.into(), None).unwrap();
    assert_eq!(transfers(&response)[0], Uint256::from(6u64 + 6 * 10));
    assert_eq!(response.messages.len(), 4 + MAX_LATE_CLOSES);
    let cursor = CURSOR.load(&deps.storage).unwrap();
    assert_eq!((cursor.epoch.u64(), cursor.elapsed), (9, 0));
    // The retried close finishes days 9 to 11, then closes day 12.
    let response = state.settle(deps.as_mut(), 12u64.into(), None).unwrap();
    assert_eq!(transfers(&response)[0], Uint256::from(4u64 * 10));
    assert!(state
        .settle(deps.as_mut(), 12u64.into(), None)
        .unwrap()
        .messages
        .is_empty());
}

#[test]
fn paused_catch_up_counts_late_days_as_skipped_or_partial() {
    let mut deps = mock_dependencies();
    let mut state = state();
    state.params.polynomial_factors = vec!["0.000300".into()];
    state.settle(deps.as_mut(), 1u64.into(), Some((1, 2))).unwrap();
    // Paused at the next call: no payment for the whole unsettled time.
    state.params.inflation_enabled = false;
    let response = state.settle(deps.as_mut(), 3u64.into(), None).unwrap();
    assert!(response.messages.is_empty());
    // Day 1 was partly paid, so it counts toward the period. Days 2 and 3
    // had no enabled call, so they are skipped.
    assert_eq!(state.skipped_epochs.u64(), 2);
    assert_eq!(state.period.u64(), 0);
}
