use nibiru_std::cw::{
    from_json,
    testing::{mock_dependencies, mock_env, mock_info},
    Timestamp,
};

use super::*;

fn epoch(identifier: &str) -> EpochInfo {
    EpochInfo {
        identifier: identifier.into(),
        start_time_ns: Int128::new(100),
        duration_ns: Int64::new(500),
        current_epoch: Uint64::zero(),
        current_epoch_start_time_ns: Int128::new(-62_135_596_800_000_000_000),
        epoch_counting_started: false,
        current_epoch_start_height: Int64::new(1),
    }
}

fn initialize(deps: DepsMut, epochs: Vec<EpochInfo>) {
    instantiate(
        deps,
        mock_env(),
        mock_info("bootstrap", &[]),
        InstantiateMsg { epochs },
    )
    .unwrap();
}

fn tick(deps: DepsMut, timestamp: u64, height: u64) -> Vec<EpochTransition> {
    let mut env = mock_env();
    env.block.time = Timestamp::from_nanos(timestamp);
    env.block.height = height;
    let response = sudo(deps, env, SudoMsg::BeginBlock {}).unwrap();
    assert!(response.events.is_empty());
    assert!(response.messages.is_empty());
    from_json::<BeginBlockResponse>(response.data.unwrap())
        .unwrap()
        .transitions
}

fn current_epoch(deps: Deps, identifier: &str) -> StdResult<Uint64> {
    let response: CurrentEpochResponse = from_json(query(
        deps,
        mock_env(),
        QueryMsg::CurrentEpoch {
            identifier: identifier.into(),
        },
    )?)?;
    Ok(response.current_epoch)
}

#[test]
fn first_epoch_starts_at_exact_start_time_and_rolls_at_exact_deadline() {
    let mut deps = mock_dependencies();
    initialize(deps.as_mut(), vec![epoch("day")]);

    assert!(tick(deps.as_mut(), 99, 2).is_empty());
    let first = tick(deps.as_mut(), 100, 3);
    assert_eq!(
        first,
        vec![EpochTransition {
            identifier: "day".into(),
            ended_epoch: None,
            started_epoch: Uint64::one(),
        }]
    );
    assert!(tick(deps.as_mut(), 599, 4).is_empty());
    let rolled = tick(deps.as_mut(), 600, 5);
    assert_eq!(rolled[0].ended_epoch, Some(Uint64::one()));
    assert_eq!(rolled[0].started_epoch, Uint64::new(2));
    let saved = EPOCHS.load(&deps.storage, "day").unwrap();
    assert_eq!(saved.current_epoch_start_time_ns, Int128::new(600));
    assert_eq!(saved.current_epoch_start_height, Int64::new(5));
}

#[test]
fn imported_schedules_roll_once_after_a_gap_in_go_key_order() {
    let mut deps = mock_dependencies();
    let mut day = epoch("day");
    day.current_epoch = Uint64::new(42);
    day.epoch_counting_started = true;
    day.current_epoch_start_time_ns = Int128::new(100);
    day.current_epoch_start_height = Int64::new(90);
    let week = EpochInfo {
        identifier: "week".into(),
        ..day.clone()
    };
    let half_hour = EpochInfo {
        identifier: "30 min".into(),
        ..day.clone()
    };
    initialize(
        deps.as_mut(),
        vec![week.clone(), day.clone(), half_hour.clone()],
    );

    let imported: EpochInfosResponse = from_json(
        query(deps.as_ref(), mock_env(), QueryMsg::EpochInfos {}).unwrap(),
    )
    .unwrap();
    assert_eq!(imported.epochs, vec![half_hour, day, week]);
    let transitions = tick(deps.as_mut(), 10_000, 2_000);
    let keys: Vec<_> =
        transitions.iter().map(|t| t.identifier.as_str()).collect();
    assert_eq!(keys, ["30 min", "day", "week"]);
    for transition in transitions {
        assert_eq!(transition.ended_epoch, Some(Uint64::new(42)));
        assert_eq!(transition.started_epoch, Uint64::new(43));
    }
    assert!(tick(deps.as_mut(), 10_001, 2_001).is_empty());
    assert_eq!(
        current_epoch(deps.as_ref(), "day").unwrap(),
        Uint64::new(43)
    );
    assert!(current_epoch(deps.as_ref(), "missing").is_err());
}

#[test]
fn nonzero_negative_duration_is_accepted_like_go_genesis() {
    let mut deps = mock_dependencies();
    let mut schedule = epoch("day");
    schedule.duration_ns = Int64::new(-500);
    initialize(deps.as_mut(), vec![schedule]);
    assert!(tick(deps.as_mut(), 99, 2).is_empty());
    assert_eq!(tick(deps.as_mut(), 100, 3).len(), 1);
    assert_eq!(tick(deps.as_mut(), 101, 4)[0].started_epoch, Uint64::new(2));
}

#[test]
fn invalid_imports_fail() {
    let mut zero_duration = epoch("day");
    zero_duration.duration_ns = Int64::zero();
    let mut negative_height = epoch("day");
    negative_height.current_epoch_start_height = Int64::new(-1);
    for invalid in [
        vec![epoch("day"), epoch("day")],
        vec![epoch("")],
        vec![epoch("day\0week")],
        vec![zero_duration],
        vec![negative_height],
    ] {
        let mut deps = mock_dependencies();
        assert!(instantiate(
            deps.as_mut(),
            mock_env(),
            mock_info("bootstrap", &[]),
            InstantiateMsg { epochs: invalid },
        )
        .is_err());
    }
}

fn next_due(deps: Deps) -> i64 {
    let raw = deps.storage.get(NEXT_DUE_KEY).unwrap();
    i64::from_be_bytes(raw.try_into().unwrap())
}

#[test]
fn instantiate_leaves_the_deadline_to_begin_block() {
    let mut deps = mock_dependencies();
    let msg: InstantiateMsg = from_json(b"{}").unwrap();
    assert!(msg.epochs.is_empty());
    initialize(deps.as_mut(), vec![epoch("day")]);
    assert!(deps.storage.get(NEXT_DUE_KEY).is_none());
    assert!(tick(deps.as_mut(), 1, 2).is_empty());
    assert_eq!(next_due(deps.as_ref()), 100);
}

#[test]
fn next_due_tracks_the_earliest_schedule_change() {
    let mut deps = mock_dependencies();
    let mut week = epoch("week");
    week.duration_ns = Int64::new(2_000);
    initialize(deps.as_mut(), vec![epoch("day"), week]);
    // Neither schedule has started: both are due at their start time.
    assert!(tick(deps.as_mut(), 99, 2).is_empty());
    assert_eq!(next_due(deps.as_ref()), 100);
    assert_eq!(tick(deps.as_mut(), 100, 3).len(), 2);
    assert_eq!(next_due(deps.as_ref()), 600);

    // A block before the deadline never changes state.
    assert!(tick(deps.as_mut(), 599, 4).is_empty());
    let rolled = tick(deps.as_mut(), 600, 5);
    assert_eq!(rolled.len(), 1);
    assert_eq!(next_due(deps.as_ref()), 1_100);
}

#[test]
fn next_due_respects_a_future_start_time_and_saturates() {
    let mut deps = mock_dependencies();
    let mut late = epoch("late");
    late.epoch_counting_started = true;
    late.current_epoch_start_time_ns = Int128::new(0);
    late.start_time_ns = Int128::new(i128::from(i64::MAX) + 1);
    initialize(deps.as_mut(), vec![late]);
    assert!(tick(deps.as_mut(), 1, 2).is_empty());
    assert_eq!(next_due(deps.as_ref()), i64::MAX);

    let mut deps = mock_dependencies();
    initialize(deps.as_mut(), vec![]);
    assert!(tick(deps.as_mut(), 1, 2).is_empty());
    assert_eq!(next_due(deps.as_ref()), i64::MAX);

    // A pre-1970 start rolls at once; the deadline saturates until then.
    let mut deps = mock_dependencies();
    let mut old = epoch("old");
    old.start_time_ns = Int128::new(i128::from(i64::MIN) - 1);
    old.duration_ns = Int64::new(i64::MAX);
    initialize(deps.as_mut(), vec![old]);
    assert_eq!(tick(deps.as_mut(), 1, 2).len(), 1);
    assert_eq!(next_due(deps.as_ref()), i64::MAX);
}
