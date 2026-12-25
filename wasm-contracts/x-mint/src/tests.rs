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
        .after_epoch_end(deps.as_ref(), DAY, 1u64.into())
        .is_ok());
    deps.querier
        .update_ext_raw(|_, _| Ok(Some(Binary::from(b"bad"))));
    assert!(state()
        .after_epoch_end(deps.as_ref(), DAY, 1u64.into())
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
        let deps = mock_dependencies();
        let response = state
            .after_epoch_end(deps.as_ref(), DAY, 1u64.into())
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
    let deps = mock_dependencies();
    state.period = 96u64.into();
    assert!(state
        .after_epoch_end(deps.as_ref(), DAY, 1u64.into())
        .unwrap()
        .messages
        .is_empty());
    state.period = 0u64.into();
    state.params.polynomial_factors = vec!["-0.1".into()];
    assert!(state
        .after_epoch_end(deps.as_ref(), DAY, 1u64.into())
        .unwrap()
        .messages
        .is_empty());
    state.params.polynomial_factors = vec!["0.000015".into()];
    let response = state
        .after_epoch_end(deps.as_ref(), DAY, 30u64.into())
        .unwrap();
    assert_eq!(response.messages.len(), 1);
    assert!(
        matches!(response.messages[0].msg, CosmosMsg::Custom(HostMsg::InflationEvent{amount,..}) if amount.is_zero())
    );
    assert_eq!(state.period.u64(), 1);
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
    let deps = mock_dependencies();
    let mut state = state();
    state.params.inflation_enabled = false;
    state.params.has_inflation_started = false;
    state
        .after_epoch_end(deps.as_ref(), "week", 70u64.into())
        .unwrap();
    assert!(state.skipped_epochs.is_zero());

    state
        .after_epoch_end(deps.as_ref(), DAY, 10u64.into())
        .unwrap();
    assert_eq!(state.skipped_epochs.u64(), 10);
    state.params.has_inflation_started = true;
    state
        .after_epoch_end(deps.as_ref(), DAY, 11u64.into())
        .unwrap();
    assert_eq!(state.skipped_epochs.u64(), 11);

    state.params.inflation_enabled = true;
    let result = state
        .after_epoch_end(deps.as_ref(), DAY, 41u64.into())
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
