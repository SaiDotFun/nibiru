use super::*;
use nibiru_std::cw::{
    from_json,
    testing::{mock_dependencies, mock_env, mock_info},
};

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
        assert_eq!(
            state.plan(DAY).unwrap(),
            EpochPlan::Allocate {
                provision: provision.into(),
                amount: minted.into(),
                staking_rewards: staking.into(),
                community_pool: community.into(),
            }
        );
    }
    state.period = 96u64.into();
    assert_eq!(state.plan(DAY).unwrap(), EpochPlan::NoProvision);
    state.period = 0u64.into();
    state.params.polynomial_factors = vec!["-0.1".into()];
    assert_eq!(state.plan(DAY).unwrap(), EpochPlan::NoProvision);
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
fn disabled_epochs_and_failures_match_go_counter_transitions() {
    let mut state = state();
    state.params.inflation_enabled = false;
    state.params.has_inflation_started = false;
    state.complete("week", 70u64.into(), false).unwrap();
    assert!(state.skipped_epochs.is_zero());

    state.complete(DAY, 10u64.into(), false).unwrap();
    assert_eq!(state.skipped_epochs.u64(), 10);
    state.params.has_inflation_started = true;
    state.complete(DAY, 11u64.into(), false).unwrap();
    assert_eq!(state.skipped_epochs.u64(), 11);

    state.params.inflation_enabled = true;
    assert!(state
        .complete(DAY, 41u64.into(), false)
        .unwrap()
        .data
        .is_none());
    assert!(state.period.is_zero());
    assert_eq!(state.skipped_epochs.u64(), 11);
    let result = state.complete(DAY, 42u64.into(), true).unwrap();
    let event: CompletedEpoch = from_json(result.data.unwrap()).unwrap();
    assert_eq!(event.epoch_number.u64(), 31);
    assert_eq!(event.amount, "594248830218");
    assert_eq!(state.period.u64(), 1);
}

#[test]
fn host_messages_edit_and_query_state() {
    let mut deps = mock_dependencies();
    let mut initial = state();
    initial.params.inflation_enabled = false;
    initial.params.has_inflation_started = false;
    instantiate(deps.as_mut(), mock_env(), mock_info("host", &[]), initial)
        .unwrap();

    sudo(
        deps.as_mut(),
        mock_env(),
        SudoMsg::ToggleInflation { enabled: true },
    )
    .unwrap();
    let result = sudo(
        deps.as_mut(),
        mock_env(),
        SudoMsg::EditParams(ParamsUpdate {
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
