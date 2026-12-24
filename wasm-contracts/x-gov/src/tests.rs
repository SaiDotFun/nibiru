use nibiru_std::cw::{
    from_json,
    testing::{
        mock_dependencies, mock_env, mock_info, MockApi, MockQuerier,
        MockStorage,
    },
    to_json_vec, Binary, Env, OwnedDeps, Reply, Storage, SubMsgResponse,
    SubMsgResult, Timestamp,
};

use crate::{
    contract::{
        execute, instantiate, query, reply, sudo, SOFTWARE_UPGRADE_TYPE_URL,
    },
    error::ContractError,
    msg::{
        ExecuteMsg, GovMsg, InstantiateMsg, ProposalResponse, ProposalStatus,
        QueryMsg, SudoMsg, UpgradeMsg,
    },
    state::{PendingDispatch, PENDING_DISPATCH},
};

const DEADLINE: u64 = 123;
const PENDING_KEY: &[u8] = b"pending_dispatch_v1";
const FINALIZED_KEY: &[u8] = b"finalized_proposal_v1/1";

type TestDeps = OwnedDeps<MockStorage, MockApi, MockQuerier>;
type TestResponse = Result<nibiru_std::cw::Response<GovMsg>, ContractError>;

fn at(seconds: u64) -> Env {
    let mut env = mock_env();
    env.block.time = Timestamp::from_seconds(seconds);
    env
}

fn setup() -> TestDeps {
    let mut deps = mock_dependencies();
    instantiate(
        deps.as_mut(),
        at(100),
        mock_info("creator", &[]),
        from_json(br#"{"voters":["addr1","addr2","addr3"]}"#).unwrap(),
    )
    .unwrap();
    deps
}

fn message(value: Binary) -> UpgradeMsg {
    UpgradeMsg {
        type_url: SOFTWARE_UPGRADE_TYPE_URL.into(),
        value,
    }
}

fn submit(deps: &mut TestDeps) {
    let msg = from_json(
        br#"{"propose":{"deadline":123,"msgs":[{"type_url":"/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade","value":"EgcKA3BvYxh7"}]}}"#,
    )
    .unwrap();
    execute(deps.as_mut(), at(100), mock_info("addr1", &[]), msg).unwrap();
}

fn vote(
    deps: &mut TestDeps,
    sender: &str,
    now: u64,
    proposal_id: u64,
    yes: bool,
) -> TestResponse {
    execute(
        deps.as_mut(),
        at(now),
        mock_info(sender, &[]),
        ExecuteMsg::Vote { proposal_id, yes },
    )
}

fn finalize(deps: &mut TestDeps, now: u64, proposal_id: u64) -> TestResponse {
    sudo(deps.as_mut(), at(now), SudoMsg::Finalize { proposal_id })
}

fn result(deps: &TestDeps, proposal_id: u64) -> ProposalResponse {
    from_json(
        query(
            deps.as_ref(),
            at(DEADLINE),
            QueryMsg::Proposal { proposal_id },
        )
        .unwrap(),
    )
    .unwrap()
}

fn pass(deps: &mut TestDeps, proposal_id: u64) {
    vote(deps, "addr1", 101, proposal_id, true).unwrap();
    vote(deps, "addr2", 102, proposal_id, true).unwrap();
}

fn success_reply(id: u64) -> Reply {
    Reply {
        id,
        result: SubMsgResult::Ok(SubMsgResponse {
            events: vec![],
            data: None,
        }),
    }
}

#[test]
fn requires_three_distinct_valid_voters() {
    let mut deps = mock_dependencies();
    assert!(
        from_json::<InstantiateMsg>(br#"{"voters":["addr1","addr2"]}"#).is_err()
    );
    assert!(from_json::<InstantiateMsg>(
        br#"{"voters":["addr1","addr2","addr3","addr4"]}"#
    )
    .is_err());
    for (voter, duplicate) in [("addr1", true), ("a", false)] {
        let error = instantiate(
            deps.as_mut(),
            at(100),
            mock_info("creator", &[]),
            InstantiateMsg {
                voters: ["addr1".into(), "addr2".into(), voter.into()],
            },
        )
        .unwrap_err();
        if duplicate {
            assert_eq!(error, ContractError::DuplicateVoter);
        } else {
            assert!(matches!(error, ContractError::Std(_)));
        }
    }
}

#[test]
fn only_voters_can_propose_and_vote_and_submission_casts_no_vote() {
    let mut deps = setup();
    assert_eq!(
        execute(
            deps.as_mut(),
            at(100),
            mock_info("creator", &[]),
            ExecuteMsg::Propose {
                deadline: DEADLINE,
                msgs: vec![message(Binary::default())],
            },
        )
        .unwrap_err(),
        ContractError::Unauthorized,
    );
    submit(&mut deps);
    assert_eq!(
        result(&deps, 1),
        ProposalResponse {
            proposal_id: 1,
            yes_count: 0,
            no_count: 0,
            status: ProposalStatus::Open,
        },
    );
    assert_eq!(
        vote(&mut deps, "outsider", 101, 1, true).unwrap_err(),
        ContractError::Unauthorized,
    );
    assert!(
        from_json::<ExecuteMsg>(br#"{"finalize":{"proposal_id":1}}"#).is_err()
    );
}

#[test]
fn repeat_vote_cannot_change_tally() {
    let mut deps = setup();
    submit(&mut deps);
    vote(&mut deps, "addr1", 101, 1, true).unwrap();
    for yes in [true, false] {
        assert_eq!(
            vote(&mut deps, "addr1", 102, 1, yes).unwrap_err(),
            ContractError::DuplicateVote,
        );
    }
    let outcome = result(&deps, 1);
    assert_eq!((outcome.yes_count, outcome.no_count), (1, 0));
}

#[test]
fn deadline_is_exclusive_for_voting_and_inclusive_for_finalization() {
    let mut deps = setup();
    assert_eq!(
        execute(
            deps.as_mut(),
            at(DEADLINE),
            mock_info("addr1", &[]),
            ExecuteMsg::Propose {
                deadline: DEADLINE,
                msgs: vec![message(Binary::default())],
            },
        )
        .unwrap_err(),
        ContractError::InvalidDeadline,
    );
    submit(&mut deps);
    vote(&mut deps, "addr1", DEADLINE - 1, 1, true).unwrap();
    assert_eq!(
        finalize(&mut deps, DEADLINE - 1, 1).unwrap_err(),
        ContractError::VotingOpen,
    );
    for now in [DEADLINE, DEADLINE + 1] {
        assert_eq!(
            vote(&mut deps, "addr2", now, 1, true).unwrap_err(),
            ContractError::VotingClosed,
        );
    }
    let outcome = finalize(&mut deps, DEADLINE, 1).unwrap();
    assert!(outcome.messages.is_empty());
    assert_eq!(result(&deps, 1).status, ProposalStatus::Rejected);
    assert_eq!(
        deps.storage.get(FINALIZED_KEY).unwrap(),
        br#"{"proposal_id":1,"yes_count":1,"no_count":0,"status":"rejected"}"#,
    );
    assert!(deps.storage.get(PENDING_KEY).is_none());
    assert_eq!(
        finalize(&mut deps, DEADLINE + 1, 1).unwrap_err(),
        ContractError::ProposalClosed,
    );
}

#[test]
fn bounds_batch_count_and_decoded_payload_size_and_rejects_other_types() {
    let mut deps = setup();
    let max = message(Binary::from(vec![0; 16 * 1024]));
    let mut propose = |msgs| {
        execute(
            deps.as_mut(),
            at(100),
            mock_info("addr1", &[]),
            ExecuteMsg::Propose {
                deadline: DEADLINE,
                msgs,
            },
        )
    };
    assert_eq!(
        propose(vec![]).unwrap_err(),
        ContractError::InvalidBatchSize
    );
    assert_eq!(
        propose(vec![max.clone(); 9]).unwrap_err(),
        ContractError::InvalidBatchSize,
    );
    assert_eq!(
        propose(vec![message(Binary::from(vec![0; 16 * 1024 + 1]))])
            .unwrap_err(),
        ContractError::MessageTooLarge,
    );
    assert_eq!(
        propose(vec![UpgradeMsg {
            type_url: "/cosmos.upgrade.v1beta1.MsgCancelUpgrade".into(),
            value: Binary::default(),
        }])
        .unwrap_err(),
        ContractError::UnsupportedMessage,
    );
    let msgs = vec![message(Binary::from(vec![0; 10 * 1024])); 8];
    propose(msgs.clone()).unwrap();
    pass(&mut deps, 1);
    finalize(&mut deps, DEADLINE, 1).unwrap();
    let raw = deps.storage.get(PENDING_KEY).unwrap();
    assert!(raw.len() <= 128 * 1024);
    let pending: PendingDispatch = from_json(raw).unwrap();
    assert_eq!(pending.msgs, msgs);
}

#[test]
fn rejects_batch_one_byte_over_aggregate_limit() {
    let mut deps = setup();
    let mut msgs = vec![message(Binary::from(vec![0; 16 * 1024])); 5];
    msgs.push(message(Binary::from(vec![0; 1])));
    assert_eq!(
        execute(
            deps.as_mut(),
            at(100),
            mock_info("addr1", &[]),
            ExecuteMsg::Propose {
                deadline: DEADLINE,
                msgs,
            },
        )
        .unwrap_err(),
        ContractError::BatchTooLarge,
    );
    assert!(query(
        deps.as_ref(),
        at(100),
        QueryMsg::Proposal { proposal_id: 1 }
    )
    .is_err());
}

#[test]
fn dispatch_uses_exact_wire_and_original_message_bytes() {
    let mut deps = setup();
    submit(&mut deps);
    pass(&mut deps, 1);
    assert!(deps.storage.get(PENDING_KEY).is_none());
    assert!(deps.storage.get(FINALIZED_KEY).is_none());

    let response = finalize(&mut deps, DEADLINE, 1).unwrap();
    assert_eq!(response.messages.len(), 1);
    assert_eq!(
        to_json_vec(&response.messages[0]).unwrap(),
        br#"{"id":1,"msg":{"custom":{"gov_execute":{"proposal_id":1}}},"gas_limit":2000000,"reply_on":"always"}"#,
    );
    assert_eq!(
        deps.storage.get(PENDING_KEY).unwrap(),
        br#"{"proposal_id":1,"msgs":[{"type_url":"/cosmos.upgrade.v1beta1.MsgSoftwareUpgrade","value":"EgcKA3BvYxh7"}]}"#,
    );
    assert_eq!(result(&deps, 1).status, ProposalStatus::Executing);
    assert!(deps.storage.get(FINALIZED_KEY).is_none());

    reply(deps.as_mut(), at(DEADLINE), success_reply(1)).unwrap();
    assert!(deps.storage.get(PENDING_KEY).is_none());
    assert_eq!(result(&deps, 1).status, ProposalStatus::Executed);
    assert_eq!(
        deps.storage.get(FINALIZED_KEY).unwrap(),
        br#"{"proposal_id":1,"yes_count":2,"no_count":0,"status":"executed"}"#,
    );
}

#[test]
fn failure_reply_keeps_tally_and_terminal_outcome() {
    let mut deps = setup();
    submit(&mut deps);
    pass(&mut deps, 1);
    vote(&mut deps, "addr3", 103, 1, false).unwrap();
    finalize(&mut deps, DEADLINE, 1).unwrap();

    let callback = Reply {
        id: 1,
        result: SubMsgResult::Err("handler rejected batch".into()),
    };
    let response = reply(deps.as_mut(), at(DEADLINE), callback.clone()).unwrap();
    assert!(response.messages.is_empty());
    assert!(deps.storage.get(PENDING_KEY).is_none());
    assert_eq!(
        deps.storage.get(FINALIZED_KEY).unwrap(),
        br#"{"proposal_id":1,"yes_count":2,"no_count":1,"status":"failed"}"#,
    );
    assert_eq!(
        deps.storage.get(FINALIZED_KEY).unwrap(),
        query(
            deps.as_ref(),
            at(DEADLINE),
            from_json(br#"{"proposal":{"proposal_id":1}}"#).unwrap(),
        )
        .unwrap()
        .as_slice(),
    );
    assert!(reply(deps.as_mut(), at(DEADLINE), callback).is_err());
    assert_eq!(
        vote(&mut deps, "addr3", DEADLINE + 1, 1, true).unwrap_err(),
        ContractError::ProposalClosed,
    );
    assert_eq!(
        finalize(&mut deps, DEADLINE + 1, 1).unwrap_err(),
        ContractError::ProposalClosed,
    );
    assert_eq!(result(&deps, 1).status, ProposalStatus::Failed);
}

#[test]
fn unsupported_reply_and_competing_finalization_preserve_in_flight_dispatch() {
    let mut deps = setup();
    for id in [1, 2] {
        submit(&mut deps);
        pass(&mut deps, id);
    }
    assert!(reply(deps.as_mut(), at(DEADLINE), success_reply(1)).is_err());
    finalize(&mut deps, DEADLINE, 1).unwrap();
    let original_pending = deps.storage.get(PENDING_KEY).unwrap();
    assert_eq!(
        finalize(&mut deps, DEADLINE, 1).unwrap_err(),
        ContractError::ProposalClosed,
    );
    assert_eq!(
        finalize(&mut deps, DEADLINE, 2).unwrap_err(),
        ContractError::DispatchPending,
    );
    assert_eq!(
        reply(deps.as_mut(), at(DEADLINE), success_reply(2)).unwrap_err(),
        ContractError::UnsupportedReply(2),
    );
    assert_eq!(deps.storage.get(PENDING_KEY).unwrap(), original_pending);
    assert_eq!(result(&deps, 1).status, ProposalStatus::Executing);
    assert_eq!(result(&deps, 2).status, ProposalStatus::Open);

    reply(deps.as_mut(), at(DEADLINE), success_reply(1)).unwrap();
    finalize(&mut deps, DEADLINE, 2).unwrap();
    reply(deps.as_mut(), at(DEADLINE), success_reply(1)).unwrap();
    assert_eq!(
        deps.storage.get(b"finalized_proposal_v1/2").unwrap(),
        br#"{"proposal_id":2,"yes_count":2,"no_count":0,"status":"executed"}"#,
    );
}

#[test]
fn reply_rejects_pending_record_for_open_proposal() {
    let mut deps = setup();
    submit(&mut deps);
    PENDING_DISPATCH
        .save(
            &mut deps.storage,
            &PendingDispatch {
                proposal_id: 1,
                msgs: vec![message(Binary::default())],
            },
        )
        .unwrap();
    assert_eq!(
        reply(deps.as_mut(), at(DEADLINE), success_reply(1)).unwrap_err(),
        ContractError::ProposalNotExecuting,
    );
    assert!(deps.storage.get(PENDING_KEY).is_some());
    assert!(deps.storage.get(FINALIZED_KEY).is_none());
    assert_eq!(result(&deps, 1).status, ProposalStatus::Open);
}
