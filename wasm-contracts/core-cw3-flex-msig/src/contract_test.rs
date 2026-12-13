use crate::state::ProposalStatus as Status;
use cosmwasm_std::{
    coin, coins, Addr, BankMsg, BlockInfo, Coin, CosmosMsg, Decimal, Empty,
    Timestamp, Uint128,
};

use crate::contract::*;
use crate::msg::{
    ExecuteMsg, InstantiateMsg, ProposalListResponse, ProposalResponse, QueryMsg,
};
use crate::ContractError;
use cw2::{query_contract_info, ContractVersion};
use cw20::{Cw20Coin, UncheckedDenom};
use cw3::{
    DepositError, UncheckedDepositInfo, Vote, VoteInfo, VoteListResponse,
    VoteResponse, VoterDetail, VoterListResponse, VoterResponse,
};
use cw4::{Cw4ExecuteMsg, Member, MemberChangedHookMsg, MemberDiff};
use cw4_group::helpers::Cw4GroupContract;
use cw_multi_test::{
    next_block, App, AppBuilder, AppResponse, BankSudo, Contract,
    ContractWrapper, Executor, SudoMsg,
};
use cw_utils::{Duration, Expiration, Threshold, ThresholdResponse};
use easy_addr::addr;

pub type TestResult = Result<(), anyhow::Error>;

const OWNER: &str = addr!("admin0001");
const VOTER1: &str = addr!("voter0001");
const VOTER2: &str = addr!("voter0002");
const VOTER3: &str = addr!("voter0003");
const VOTER4: &str = addr!("voter0004");
const VOTER5: &str = addr!("voter0005");
const SOMEBODY: &str = addr!("somebody");
const NEWBIE: &str = addr!("newbie");

fn member<T: Into<String>>(addr: T, weight: u64) -> Member {
    Member {
        addr: addr.into(),
        weight,
    }
}

pub fn contract_flex() -> Box<dyn Contract<Empty>> {
    let contract = ContractWrapper::new(
        crate::contract::execute,
        crate::contract::instantiate,
        crate::contract::query,
    );
    Box::new(contract)
}

pub fn contract_group() -> Box<dyn Contract<Empty>> {
    let contract = ContractWrapper::new(
        cw4_group::contract::execute,
        cw4_group::contract::instantiate,
        cw4_group::contract::query,
    );
    Box::new(contract)
}

fn contract_cw20() -> Box<dyn Contract<Empty>> {
    let contract = ContractWrapper::new(
        cw20_base::contract::execute,
        cw20_base::contract::instantiate,
        cw20_base::contract::query,
    );
    Box::new(contract)
}

fn mock_app(init_funds: &[Coin]) -> App {
    AppBuilder::new().build(|router, _, storage| {
        router
            .bank
            .init_balance(storage, &Addr::unchecked(OWNER), init_funds.to_vec())
            .unwrap();
    })
}

// uploads code and returns address of group contract
pub(crate) fn instantiate_group(
    app: &mut App,
    members: Vec<Member>,
) -> anyhow::Result<Addr> {
    let group_id = app.store_code(contract_group());
    let msg = cw4_group::msg::InstantiateMsg {
        admin: Some(OWNER.into()),
        members,
    };
    app.instantiate_contract(
        group_id,
        Addr::unchecked(OWNER),
        &msg,
        &[],
        "group",
        None,
    )
}

#[track_caller]
fn instantiate_flex(
    app: &mut App,
    group: Addr,
    threshold: Threshold,
    max_voting_period: Duration,
    executor: Option<crate::state::Executor>,
    proposal_deposit: Option<UncheckedDepositInfo>,
) -> anyhow::Result<Addr> {
    let flex_id = app.store_code(contract_flex());
    let reject_threshold = match threshold {
        Threshold::AbsoluteCount { .. } => None,
        _ => Some(13),
    };
    let msg = crate::msg::InstantiateMsg {
        group_addr: group.to_string(),
        threshold,
        reject_threshold,
        max_voting_period,
        executor,
        proposal_deposit,
    };
    app.instantiate_contract(
        flex_id,
        Addr::unchecked(OWNER),
        &msg,
        &[],
        "flex",
        None,
    )
}

// this will set up both contracts, instantiating the group with
// all voters defined above, and the multisig pointing to it and given threshold criteria.
// Returns (multisig address, group address).
#[track_caller]
fn setup_test_case_fixed(
    app: &mut App,
    weight_needed: u64,
    max_voting_period: Duration,
    init_funds: Vec<Coin>,
    multisig_as_group_admin: bool,
) -> anyhow::Result<(Addr, Addr)> {
    setup_test_case(
        app,
        Threshold::AbsoluteCount {
            weight: weight_needed,
        },
        max_voting_period,
        init_funds,
        multisig_as_group_admin,
        None,
        None,
    )
}

#[track_caller]
fn setup_test_case(
    app: &mut App,
    threshold: Threshold,
    max_voting_period: Duration,
    init_funds: Vec<Coin>,
    multisig_as_group_admin: bool,
    executor: Option<crate::state::Executor>,
    proposal_deposit: Option<UncheckedDepositInfo>,
) -> anyhow::Result<(Addr, Addr)> {
    // 1. Instantiate group contract with members (and OWNER as admin)
    let members = vec![
        member(OWNER, 0),
        member(VOTER1, 1),
        member(VOTER2, 2),
        member(VOTER3, 3),
        member(VOTER4, 12), // so that he alone can pass a 50 / 52% threshold proposal
        member(VOTER5, 5),
    ];
    let group_addr = instantiate_group(app, members)?;
    app.update_block(next_block);

    // 2. Set up Multisig backed by this group
    let flex_addr = instantiate_flex(
        app,
        group_addr.clone(),
        threshold,
        max_voting_period,
        executor,
        proposal_deposit,
    )?;
    app.update_block(next_block);

    // 3. (Optional) Set the multisig as the group owner
    if multisig_as_group_admin {
        let update_admin = Cw4ExecuteMsg::UpdateAdmin {
            admin: Some(flex_addr.to_string()),
        };
        app.execute_contract(
            Addr::unchecked(OWNER),
            group_addr.clone(),
            &update_admin,
            &[],
        )?;
        app.update_block(next_block);
    }

    // Bonus: set some funds on the multisig contract for future proposals
    if !init_funds.is_empty() {
        app.send_tokens(Addr::unchecked(OWNER), flex_addr.clone(), &init_funds)?;
    }
    Ok((flex_addr, group_addr))
}

fn parse_proposal_id(res: &AppResponse) -> anyhow::Result<u64> {
    Ok(res.custom_attrs(1)[2].value.parse()?)
}

fn proposal_info() -> (Vec<CosmosMsg<Empty>>, String, String) {
    let bank_msg = BankMsg::Send {
        to_address: SOMEBODY.into(),
        amount: coins(1, "BTC"),
    };
    let msgs = vec![bank_msg.into()];
    let title = "Pay somebody".to_string();
    let description = "Do I pay her?".to_string();
    (msgs, title, description)
}

fn pay_somebody_proposal() -> ExecuteMsg {
    let (msgs, title, description) = proposal_info();
    ExecuteMsg::Propose {
        title,
        description,
        msgs,
        latest: None,
    }
}

fn text_proposal() -> ExecuteMsg {
    let (_, title, description) = proposal_info();
    ExecuteMsg::Propose {
        title,
        description,
        msgs: vec![],
        latest: None,
    }
}

#[test]
fn test_instantiate_works() -> TestResult {
    let mut app = mock_app(&[]);

    // make a simple group
    let group_addr = instantiate_group(&mut app, vec![member(OWNER, 1)])?;
    let flex_id = app.store_code(contract_flex());

    let max_voting_period = Duration::Time(1234567);

    // Zero required weight fails
    let instantiate_msg = InstantiateMsg {
        reject_threshold: None,
        group_addr: group_addr.to_string(),
        threshold: Threshold::ThresholdQuorum {
            threshold: Decimal::zero(),
            quorum: Decimal::percent(1),
        },
        max_voting_period,
        executor: None,
        proposal_deposit: None,
    };
    let err = app
        .instantiate_contract(
            flex_id,
            Addr::unchecked(OWNER),
            &instantiate_msg,
            &[],
            "zero required weight",
            None,
        )
        .unwrap_err();
    assert_eq!(
        ContractError::Threshold(cw_utils::ThresholdError::InvalidThreshold {}),
        err.downcast().unwrap()
    );

    // Total weight less than required weight not allowed
    let instantiate_msg = InstantiateMsg {
        reject_threshold: None,
        group_addr: group_addr.to_string(),
        threshold: Threshold::AbsoluteCount { weight: 100 },
        max_voting_period,
        executor: None,
        proposal_deposit: None,
    };
    let err = app
        .instantiate_contract(
            flex_id,
            Addr::unchecked(OWNER),
            &instantiate_msg,
            &[],
            "high required weight",
            None,
        )
        .unwrap_err();
    assert_eq!(
        ContractError::Threshold(cw_utils::ThresholdError::UnreachableWeight {}),
        err.downcast().unwrap()
    );

    let mut instantiate_msg = InstantiateMsg {
        group_addr: group_addr.to_string(),
        threshold: Threshold::AbsolutePercentage {
            percentage: Decimal::percent(50),
        },
        reject_threshold: None,
        max_voting_period,
        executor: None,
        proposal_deposit: None,
    };
    let err = app
        .instantiate_contract(
            flex_id,
            Addr::unchecked(OWNER),
            &instantiate_msg,
            &[],
            "missing no threshold",
            None,
        )
        .unwrap_err();
    assert_eq!(
        ContractError::MissingRejectThreshold {},
        err.downcast().unwrap()
    );

    instantiate_msg.reject_threshold = Some(1);
    let explicit = app.instantiate_contract(
        flex_id,
        Addr::unchecked(OWNER),
        &instantiate_msg,
        &[],
        "explicit threshold",
        None,
    )?;
    let reject_threshold: u64 = app
        .wrap()
        .query_wasm_smart(&explicit, &QueryMsg::RejectThreshold {})?;
    assert_eq!(reject_threshold, 1);

    // All valid
    let instantiate_msg = InstantiateMsg {
        reject_threshold: None,
        group_addr: group_addr.to_string(),
        threshold: Threshold::AbsoluteCount { weight: 1 },
        max_voting_period,
        executor: None,
        proposal_deposit: None,
    };
    let flex_addr = app.instantiate_contract(
        flex_id,
        Addr::unchecked(OWNER),
        &instantiate_msg,
        &[],
        "all good",
        None,
    )?;

    let reject_threshold: u64 = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::RejectThreshold {})?;
    assert_eq!(reject_threshold, 1);

    // Verify contract version set properly
    let version = query_contract_info(&app.wrap(), flex_addr.clone())?;
    assert_eq!(
        ContractVersion {
            contract: CONTRACT_NAME.to_string(),
            version: CONTRACT_VERSION.to_string(),
        },
        version,
    );

    // Get voters query
    let voters: VoterListResponse = app.wrap().query_wasm_smart(
        &flex_addr,
        &QueryMsg::ListVoters {
            start_after: None,
            limit: None,
        },
    )?;
    assert_eq!(
        voters.voters,
        vec![VoterDetail {
            addr: OWNER.into(),
            weight: 1
        }]
    );
    Ok(())
}

#[test]
fn test_propose_works() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let required_weight = 4;
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case_fixed(
        &mut app,
        required_weight,
        voting_period,
        init_funds,
        false,
    )?;

    let proposal = pay_somebody_proposal();
    // Only voters can propose
    let err = app
        .execute_contract(
            Addr::unchecked(SOMEBODY),
            flex_addr.clone(),
            &proposal,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    // Wrong expiration option fails
    let msgs = match proposal.clone() {
        ExecuteMsg::Propose { msgs, .. } => msgs,
        _ => panic!("Wrong variant"),
    };
    let proposal_wrong_exp = ExecuteMsg::Propose {
        title: "Rewarding somebody".to_string(),
        description: "Do we reward her?".to_string(),
        msgs,
        latest: Some(Expiration::AtHeight(123456)),
    };
    let err = app
        .execute_contract(
            Addr::unchecked(OWNER),
            flex_addr.clone(),
            &proposal_wrong_exp,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::WrongExpiration {}, err.downcast().unwrap());

    // Proposal from voter works
    let res = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1),
        [
            ("action", "propose"),
            ("sender", VOTER3),
            ("proposal_id", "1"),
            ("status", "Open"),
        ],
    );

    // Proposal from voter with enough vote power directly passes
    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr,
        &proposal,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1),
        [
            ("action", "propose"),
            ("sender", VOTER4),
            ("proposal_id", "2"),
            ("status", "Passed"),
        ],
    );
    Ok(())
}

fn get_tally(
    app: &App,
    flex_addr: &str,
    proposal_id: u64,
) -> anyhow::Result<u64> {
    // Get all the voters on the proposal
    let voters = QueryMsg::ListVotes {
        proposal_id,
        start_after: None,
        limit: None,
    };
    let votes: VoteListResponse =
        app.wrap().query_wasm_smart(flex_addr, &voters)?;
    // Sum the weights of the Yes votes to get the tally
    Ok(votes
        .votes
        .iter()
        .filter(|&v| v.vote == Vote::Yes)
        .map(|v| v.weight)
        .sum())
}

fn expire(voting_period: Duration) -> impl Fn(&mut BlockInfo) {
    move |block: &mut BlockInfo| {
        match voting_period {
            Duration::Time(duration) => {
                block.time = block.time.plus_seconds(duration + 1)
            }
            Duration::Height(duration) => block.height += duration + 1,
        };
    }
}

fn unexpire(voting_period: Duration) -> impl Fn(&mut BlockInfo) {
    move |block: &mut BlockInfo| {
        match voting_period {
            Duration::Time(duration) => {
                block.time = Timestamp::from_nanos(
                    block.time.nanos() - (duration * 1_000_000_000),
                );
            }
            Duration::Height(duration) => block.height -= duration,
        };
    }
}

#[test]
fn test_proposal_queries() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let voting_period = Duration::Time(2000000);
    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(80),
        quorum: Decimal::percent(20),
    };
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // create proposal with 1 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    let proposal_id1: u64 = parse_proposal_id(&res)?;

    // another proposal immediately passes
    app.update_block(next_block);
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    let proposal_id2: u64 = parse_proposal_id(&res)?;

    // expire them both
    app.update_block(expire(voting_period));

    // add one more open proposal, 2 votes
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    let proposal_id3: u64 = parse_proposal_id(&res)?;
    let proposed_at = app.block_info();

    // next block, let's query them all... make sure status is properly updated (1 should be rejected in query)
    app.update_block(next_block);
    let list_query = QueryMsg::ListProposals {
        start_after: None,
        limit: None,
    };
    let res: ProposalListResponse =
        app.wrap().query_wasm_smart(&flex_addr, &list_query)?;
    assert_eq!(3, res.proposals.len());

    // check the id and status are properly set
    let info: Vec<_> = res.proposals.iter().map(|p| (p.id, p.status)).collect();
    let expected_info = vec![
        (proposal_id1, Status::Expired),
        (proposal_id2, Status::Passed),
        (proposal_id3, Status::Open),
    ];
    assert_eq!(expected_info, info);

    // ensure the common features are set
    let (expected_msgs, expected_title, expected_description) = proposal_info();
    for prop in res.proposals {
        assert_eq!(prop.state.title, expected_title);
        assert_eq!(prop.state.description, expected_description);
        assert_eq!(prop.state.message_count, expected_msgs.len() as u32);
        let body: crate::state::ProposalBody = app.wrap().query_wasm_smart(
            &flex_addr,
            &QueryMsg::ProposalBody {
                proposal_id: prop.id,
            },
        )?;
        assert_eq!(body.msgs, expected_msgs);
    }

    // reverse query can get just proposal_id3
    let list_query = QueryMsg::ReverseProposals {
        start_before: None,
        limit: Some(1),
    };
    let res: ProposalListResponse =
        app.wrap().query_wasm_smart(&flex_addr, &list_query)?;
    assert_eq!(1, res.proposals.len());

    let prop = &res.proposals[0];
    assert_eq!(prop.id, proposal_id3);
    assert_eq!(prop.status, Status::Open);
    assert_eq!(prop.state.created.height, proposed_at.height);
    assert_eq!(prop.state.created.time, Some(proposed_at.time));
    assert_eq!(prop.state.expires, voting_period.after(&proposed_at));
    assert_eq!(prop.state.proposer, Addr::unchecked(VOTER2));
    Ok(())
}

#[test]
fn test_vote_works() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Owner with 0 voting power cannot vote
    let yes_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    let err = app
        .execute_contract(
            Addr::unchecked(OWNER),
            flex_addr.clone(),
            &yes_vote,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    // Only voters can vote
    let err = app
        .execute_contract(
            Addr::unchecked(SOMEBODY),
            flex_addr.clone(),
            &yes_vote,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    // But voter1 can
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER1),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Open"),
        ],
    );

    // Voting the same way again is idempotent and does not double-count weight.
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER1),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Open"),
        ],
    );

    // No/Veto votes have no effect on the tally
    // Compute the current tally
    let tally = get_tally(&app, flex_addr.as_ref(), proposal_id)?;
    assert_eq!(tally, 1);

    // Cast a No vote
    let no_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::No,
    };
    let _ = app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &no_vote,
        &[],
    )?;

    // Cast a Veto vote
    let veto_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Veto,
    };
    let _ = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &veto_vote,
        &[],
    )?;

    // Tally unchanged
    assert_eq!(tally, get_tally(&app, flex_addr.as_ref(), proposal_id)?);

    let res = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER3),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Open"),
        ],
    );
    assert_eq!(4, get_tally(&app, flex_addr.as_ref(), proposal_id)?);

    // Expired proposals cannot be voted
    app.update_block(expire(voting_period));
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER4),
            flex_addr.clone(),
            &yes_vote,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Expired {}, err.downcast().unwrap());
    app.update_block(unexpire(voting_period));

    // Powerful voter supports it, so it passes
    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER4),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Passed"),
        ],
    );

    // Passed proposals can still be voted (while they are not expired or executed)
    let res = app.execute_contract(
        Addr::unchecked(VOTER5),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    // Verify
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER5),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Passed")
        ]
    );

    // query individual votes
    // initial (with 0 weight)
    let voter = OWNER.into();
    let vote: VoteResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Vote { proposal_id, voter })?;
    assert_eq!(
        vote.vote.unwrap(),
        VoteInfo {
            proposal_id,
            voter: OWNER.into(),
            vote: Vote::Yes,
            weight: 0
        }
    );

    // nay sayer
    let voter = VOTER2.into();
    let vote: VoteResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Vote { proposal_id, voter })?;
    assert_eq!(
        vote.vote.unwrap(),
        VoteInfo {
            proposal_id,
            voter: VOTER2.into(),
            vote: Vote::No,
            weight: 2
        }
    );

    // non-voter
    let voter = SOMEBODY.into();
    let vote: VoteResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Vote { proposal_id, voter })?;
    assert!(vote.vote.is_none());

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Cast a No vote
    let no_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::No,
    };
    let _ = app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &no_vote,
        &[],
    )?;

    // Powerful voter opposes it, so it rejects
    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &no_vote,
        &[],
    )?;

    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER4),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Rejected"),
        ],
    );

    let err = app
        .execute_contract(
            Addr::unchecked(VOTER5),
            flex_addr,
            &ExecuteMsg::Vote {
                proposal_id,
                vote: Vote::Yes,
            },
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::NotOpen {}, err.downcast().unwrap());
    Ok(())
}

#[test]
fn test_vote_replacement_works() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        true,
        None,
        None,
    )?;
    let prop_status = |app: &App, proposal_id: u64| -> anyhow::Result<Status> {
        let prop: ProposalResponse = app
            .wrap()
            .query_wasm_smart(&flex_addr, &QueryMsg::Proposal { proposal_id })?;
        Ok(prop.status)
    };

    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &pay_somebody_proposal(),
        &[],
    )?;
    let proposal_id: u64 = parse_proposal_id(&res)?;
    let voter4_yes = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    let voter4_no = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::No,
    };

    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &voter4_yes,
        &[],
    )?;
    assert_eq!(prop_status(&app, proposal_id)?, Status::Passed);

    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &voter4_yes,
        &[],
    )?;
    assert_eq!(get_tally(&app, flex_addr.as_ref(), proposal_id)?, 12);

    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &voter4_no,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER4),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Open"),
        ],
    );
    assert_eq!(prop_status(&app, proposal_id)?, Status::Open);
    assert_eq!(get_tally(&app, flex_addr.as_ref(), proposal_id)?, 0);

    let err = app
        .execute_contract(
            Addr::unchecked(SOMEBODY),
            flex_addr.clone(),
            &ExecuteMsg::Execute { proposal_id },
            &[],
        )
        .unwrap_err();
    assert_eq!(
        ContractError::WrongExecuteStatus {},
        err.downcast().unwrap()
    );

    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &voter4_yes,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER4),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Passed"),
        ],
    );
    assert_eq!(prop_status(&app, proposal_id)?, Status::Passed);

    app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr.clone(),
        &ExecuteMsg::Execute { proposal_id },
        &[],
    )?;

    let err = app
        .execute_contract(
            Addr::unchecked(VOTER4),
            flex_addr.clone(),
            &voter4_no,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::NotOpen {}, err.downcast().unwrap());

    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &pay_somebody_proposal(),
        &[],
    )?;
    let expired_proposal_id: u64 = res.custom_attrs(1)[2].value.parse()?;
    let expired_no = ExecuteMsg::Vote {
        proposal_id: expired_proposal_id,
        vote: Vote::No,
    };
    let expired_yes = ExecuteMsg::Vote {
        proposal_id: expired_proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &expired_no,
        &[],
    )?;
    app.update_block(expire(voting_period));

    let err = app
        .execute_contract(
            Addr::unchecked(VOTER4),
            flex_addr.clone(),
            &expired_yes,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Expired {}, err.downcast().unwrap());

    app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr.clone(),
        &ExecuteMsg::Close {
            proposal_id: expired_proposal_id,
        },
        &[],
    )?;

    let err = app
        .execute_contract(Addr::unchecked(VOTER4), flex_addr, &expired_yes, &[])
        .unwrap_err();
    assert_eq!(ContractError::NotOpen {}, err.downcast().unwrap());
    Ok(())
}

#[test]
fn test_execute_works() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        true,
        None,
        None,
    )?;

    // ensure we have cash to cover the proposal
    let contract_bal = app.wrap().query_balance(&flex_addr, "BTC")?;
    assert_eq!(contract_bal, coin(10, "BTC"));

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Only Passed can be executed
    let execution = ExecuteMsg::Execute { proposal_id };
    let err = app
        .execute_contract(
            Addr::unchecked(OWNER),
            flex_addr.clone(),
            &execution,
            &[],
        )
        .unwrap_err();
    assert_eq!(
        ContractError::WrongExecuteStatus {},
        err.downcast().unwrap()
    );

    // Vote it, so it passes
    let vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    let res = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER4),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Passed"),
        ],
    );

    // In passing: Try to close Passed fails
    let closing = ExecuteMsg::Close { proposal_id };
    let err = app
        .execute_contract(
            Addr::unchecked(OWNER),
            flex_addr.clone(),
            &closing,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::WrongCloseStatus {}, err.downcast().unwrap());

    // Execute works. Anybody can execute Passed proposals
    let res = app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr.clone(),
        &execution,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "execute"),
            ("sender", SOMEBODY),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Executed"),
        ],
    );

    // verify money was transfered
    let some_bal = app.wrap().query_balance(SOMEBODY, "BTC")?;
    assert_eq!(some_bal, coin(1, "BTC"));
    let contract_bal = app.wrap().query_balance(&flex_addr, "BTC")?;
    assert_eq!(contract_bal, coin(9, "BTC"));

    // In passing: Try to close Executed fails
    let err = app
        .execute_contract(
            Addr::unchecked(OWNER),
            flex_addr.clone(),
            &closing,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::WrongCloseStatus {}, err.downcast().unwrap());

    // Trying to execute something that was already executed fails
    let err = app
        .execute_contract(Addr::unchecked(SOMEBODY), flex_addr, &execution, &[])
        .unwrap_err();
    assert_eq!(
        ContractError::WrongExecuteStatus {},
        err.downcast().unwrap()
    );
    Ok(())
}

#[test]
fn execute_with_executor_member() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        true,
        Some(crate::state::Executor::Member), // set executor as Member of voting group
        None,
    )?;

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Vote it, so it passes
    let vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &vote,
        &[],
    )?;

    let execution = ExecuteMsg::Execute { proposal_id };
    let err = app
        .execute_contract(
            Addr::unchecked(Addr::unchecked("anyone")), // anyone is not allowed to execute
            flex_addr.clone(),
            &execution,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    app.execute_contract(
        Addr::unchecked(Addr::unchecked(VOTER2)), // member of voting group is allowed to execute
        flex_addr,
        &execution,
        &[],
    )?;
    Ok(())
}

#[test]
fn execute_with_executor_only() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        true,
        Some(crate::state::Executor::Only(Addr::unchecked(VOTER3))), // only VOTER3 can execute proposal
        None,
    )?;

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Vote it, so it passes
    let vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &vote,
        &[],
    )?;

    let execution = ExecuteMsg::Execute { proposal_id };
    let err = app
        .execute_contract(
            Addr::unchecked(Addr::unchecked("anyone")), // anyone is not allowed to execute
            flex_addr.clone(),
            &execution,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    let err = app
        .execute_contract(
            Addr::unchecked(Addr::unchecked(VOTER1)), // VOTER1 is not allowed to execute
            flex_addr.clone(),
            &execution,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    app.execute_contract(
        Addr::unchecked(Addr::unchecked(VOTER3)), // VOTER3 is allowed to execute
        flex_addr,
        &execution,
        &[],
    )?;
    Ok(())
}

#[test]
fn proposal_pass_on_expiration() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = 2000000;
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        Duration::Time(voting_period),
        init_funds,
        true,
        None,
        None,
    )?;

    // ensure we have cash to cover the proposal
    let contract_bal = app.wrap().query_balance(&flex_addr, "BTC")?;
    assert_eq!(contract_bal, coin(10, "BTC"));

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Vote it, so it passes after voting period is over
    let vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    let res = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &vote,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "vote"),
            ("sender", VOTER3),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Open"),
        ],
    );

    // Wait until the voting period is over.
    app.update_block(|block| {
        block.time = block.time.plus_seconds(voting_period);
        block.height += std::cmp::max(1, voting_period / 5);
    });

    // Proposal should now be passed.
    let prop: ProposalResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Proposal { proposal_id })?;
    assert_eq!(prop.status, Status::Passed);

    // Closing should NOT be possible
    let err = app
        .execute_contract(
            Addr::unchecked(SOMEBODY),
            flex_addr.clone(),
            &ExecuteMsg::Close { proposal_id },
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::WrongCloseStatus {}, err.downcast().unwrap());

    // Execution should now be possible.
    let res = app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr,
        &ExecuteMsg::Execute { proposal_id },
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "execute"),
            ("sender", SOMEBODY),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Executed"),
        ],
    );
    Ok(())
}

#[test]
fn test_close_works() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Height(2000000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        true,
        None,
        None,
    )?;

    // create proposal with 0 vote power
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;

    // Non-expired proposals cannot be closed
    let closing = ExecuteMsg::Close { proposal_id };
    let err = app
        .execute_contract(
            Addr::unchecked(SOMEBODY),
            flex_addr.clone(),
            &closing,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::NotExpired {}, err.downcast().unwrap());

    // Expired proposals can be closed
    app.update_block(expire(voting_period));
    let res = app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr.clone(),
        &closing,
        &[],
    )?;
    assert_eq!(
        res.custom_attrs(1)[..4],
        [
            ("action", "close"),
            ("sender", SOMEBODY),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Rejected"),
        ],
    );

    // Trying to close it again fails
    let closing = ExecuteMsg::Close { proposal_id };
    let err = app
        .execute_contract(Addr::unchecked(SOMEBODY), flex_addr, &closing, &[])
        .unwrap_err();
    assert_eq!(ContractError::WrongCloseStatus {}, err.downcast().unwrap());
    Ok(())
}

#[test]
fn execute_group_changes_from_external() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(20000);
    let (flex_addr, group_addr) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // VOTER1 starts a proposal to send some tokens (1/4 votes)
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;
    let prop_status = |app: &App, proposal_id: u64| -> anyhow::Result<Status> {
        let query_prop = QueryMsg::Proposal { proposal_id };
        let prop: ProposalResponse =
            app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
        Ok(prop.status)
    };

    // 1/4 votes
    assert_eq!(prop_status(&app, proposal_id)?, Status::Open);

    // check current threshold (global)
    let threshold: ThresholdResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Threshold {})?;
    let expected_thresh = ThresholdResponse::ThresholdQuorum {
        total_weight: 23,
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    assert_eq!(expected_thresh, threshold);

    // a few blocks later...
    app.update_block(|block| block.height += 2);

    // Update one weight, add a voter, and remove a voter.
    let newbie: &str = NEWBIE;
    let update_msg = cw4_group::msg::ExecuteMsg::UpdateMembers {
        remove: vec![VOTER3.into()],
        add: vec![member(VOTER2, 21), member(newbie, 2)],
    };
    app.execute_contract(Addr::unchecked(OWNER), group_addr, &update_msg, &[])?;

    // check membership queries properly updated
    let query_voter = QueryMsg::Voter {
        address: VOTER3.into(),
    };
    let power: VoterResponse =
        app.wrap().query_wasm_smart(&flex_addr, &query_voter)?;
    assert_eq!(power.weight, None);

    // proposal still open
    assert_eq!(prop_status(&app, proposal_id)?, Status::Open);

    // a few blocks later...
    app.update_block(|block| block.height += 3);

    // make a second proposal
    let proposal2 = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &proposal2,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id2: u64 = parse_proposal_id(&res)?;

    // VOTER2 can pass this alone with the updated vote (newer height ignores snapshot)
    let yes_vote = ExecuteMsg::Vote {
        proposal_id: proposal_id2,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(prop_status(&app, proposal_id2)?, Status::Passed);

    let yes_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(prop_status(&app, proposal_id)?, Status::Passed);

    app.execute_contract(
        Addr::unchecked(newbie),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER3),
            flex_addr.clone(),
            &yes_vote,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    // check current threshold (global) is updated
    let threshold: ThresholdResponse = app
        .wrap()
        .query_wasm_smart(&flex_addr, &QueryMsg::Threshold {})?;
    let expected_thresh = ThresholdResponse::ThresholdQuorum {
        total_weight: 41,
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    assert_eq!(expected_thresh, threshold);

    // TODO: check proposal threshold not changed
    Ok(())
}

#[test]
fn execute_group_changes_from_proposal() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    let required_weight = 4;
    let voting_period = Duration::Time(20000);
    let (flex_addr, group_addr) = setup_test_case_fixed(
        &mut app,
        required_weight,
        voting_period,
        init_funds,
        true,
    )?;

    // Start a proposal to remove VOTER3 from the set
    let update_msg = Cw4GroupContract::new(group_addr)
        .update_members(vec![VOTER3.into()], vec![])?;
    let update_proposal = ExecuteMsg::Propose {
        title: "Kick out VOTER3".to_string(),
        description: "He's trying to steal our money".to_string(),
        msgs: vec![update_msg],
        latest: None,
    };
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &update_proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let update_proposal_id: u64 = res.custom_attrs(1)[2].value.parse()?;

    // next block...
    app.update_block(|b| b.height += 1);

    // VOTER1 starts a proposal to send some tokens
    let cash_proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &cash_proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let cash_proposal_id: u64 = res.custom_attrs(1)[2].value.parse()?;
    assert_ne!(cash_proposal_id, update_proposal_id);

    // query proposal state
    let prop_status = |app: &App, proposal_id: u64| -> anyhow::Result<Status> {
        let query_prop = QueryMsg::Proposal { proposal_id };
        let prop: ProposalResponse =
            app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
        Ok(prop.status)
    };
    assert_eq!(prop_status(&app, cash_proposal_id)?, Status::Open);
    assert_eq!(prop_status(&app, update_proposal_id)?, Status::Open);

    // next block...
    app.update_block(|b| b.height += 1);

    // Pass and execute first proposal
    let yes_vote = ExecuteMsg::Vote {
        proposal_id: update_proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    let execution = ExecuteMsg::Execute {
        proposal_id: update_proposal_id,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &execution,
        &[],
    )?;

    // ensure that the update_proposal is executed, but the other unchanged
    assert_eq!(prop_status(&app, update_proposal_id)?, Status::Executed);
    assert_eq!(prop_status(&app, cash_proposal_id)?, Status::Open);

    // next block...
    app.update_block(|b| b.height += 1);

    let yes_vote = ExecuteMsg::Vote {
        proposal_id: cash_proposal_id,
        vote: Vote::Yes,
    };
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER3),
            flex_addr.clone(),
            &yes_vote,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());
    assert_eq!(prop_status(&app, cash_proposal_id)?, Status::Open);

    // but cannot open a new one
    let cash_proposal = pay_somebody_proposal();
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER3),
            flex_addr.clone(),
            &cash_proposal,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());

    // extra: ensure no one else can call the hook
    let hook_hack = ExecuteMsg::MemberChangedHook(MemberChangedHookMsg {
        diffs: vec![MemberDiff::new(VOTER1, Some(1), None)],
    });
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER2),
            flex_addr.clone(),
            &hook_hack,
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::Unauthorized {}, err.downcast().unwrap());
    Ok(())
}

#[test]
fn percentage_handles_group_changes() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    // 51% required, which is 12 of the initial 24
    let threshold = Threshold::ThresholdQuorum {
        threshold: Decimal::percent(51),
        quorum: Decimal::percent(1),
    };
    let voting_period = Duration::Time(20000);
    let (flex_addr, group_addr) = setup_test_case(
        &mut app,
        threshold,
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // VOTER3 starts a proposal to send some tokens (3/12 votes)
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;
    let prop_status = |app: &App| -> anyhow::Result<Status> {
        let query_prop = QueryMsg::Proposal { proposal_id };
        let prop: ProposalResponse =
            app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
        Ok(prop.status)
    };

    // 3/12 votes
    assert_eq!(prop_status(&app)?, Status::Open);

    // a few blocks later...
    app.update_block(|block| block.height += 2);

    // admin changes the group (3 -> 0, 2 -> 9, 0 -> 29) - total = 56, require 29 to pass
    let newbie: &str = NEWBIE;
    let update_msg = cw4_group::msg::ExecuteMsg::UpdateMembers {
        remove: vec![VOTER3.into()],
        add: vec![member(VOTER2, 9), member(newbie, 29)],
    };
    app.execute_contract(Addr::unchecked(OWNER), group_addr, &update_msg, &[])?;

    // a few blocks later...
    app.update_block(|block| block.height += 3);

    // The old ballot remains 3. VOTER2 casts 9 against the original denominator.
    let yes_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(prop_status(&app)?, Status::Passed);

    // new proposal can be passed single-handedly by newbie
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(newbie),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id2: u64 = parse_proposal_id(&res)?;

    // check proposal2 status
    let query_prop = QueryMsg::Proposal {
        proposal_id: proposal_id2,
    };
    let prop: ProposalResponse =
        app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
    assert_eq!(Status::Passed, prop.status);
    Ok(())
}

#[test]
fn quorum_handles_group_changes() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    // 33% required for quora, which is 8 of the initial 24
    // 50% yes required to pass early (12 of the initial 24)
    let voting_period = Duration::Time(20000);
    let (flex_addr, group_addr) = setup_test_case(
        &mut app,
        Threshold::ThresholdQuorum {
            threshold: Decimal::percent(51),
            quorum: Decimal::percent(33),
        },
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // VOTER3 starts a proposal to send some tokens (3 votes)
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;
    let prop_status = |app: &App| -> anyhow::Result<Status> {
        let query_prop = QueryMsg::Proposal { proposal_id };
        let prop: ProposalResponse =
            app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
        Ok(prop.status)
    };

    // 3/12 votes - not expired
    assert_eq!(prop_status(&app)?, Status::Open);

    // a few blocks later...
    app.update_block(|block| block.height += 2);

    // admin changes the group (3 -> 0, 2 -> 9, 0 -> 28) - total = 55, require 28 to pass
    let newbie: &str = NEWBIE;
    let update_msg = cw4_group::msg::ExecuteMsg::UpdateMembers {
        remove: vec![VOTER3.into()],
        add: vec![member(VOTER2, 9), member(newbie, 29)],
    };
    app.execute_contract(Addr::unchecked(OWNER), group_addr, &update_msg, &[])?;

    // a few blocks later...
    app.update_block(|block| block.height += 3);

    // The original 3 and the new 9 meet both quorum and threshold.
    let yes_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER2),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    assert_eq!(prop_status(&app)?, Status::Passed);

    // Expiry leaves the proposal executable.
    app.update_block(expire(voting_period));
    assert_eq!(prop_status(&app)?, Status::Passed);
    Ok(())
}

#[test]
fn quorum_enforced_even_if_absolute_threshold_met() -> TestResult {
    let init_funds = coins(10, "BTC");
    let mut app = mock_app(&init_funds);

    // 33% required for quora, which is 5 of the initial 15
    // 50% yes required to pass early (8 of the initial 15)
    let voting_period = Duration::Time(20000);
    let (flex_addr, _) = setup_test_case(
        &mut app,
        // note that 60% yes is not enough to pass without 20% no as well
        Threshold::ThresholdQuorum {
            threshold: Decimal::percent(60),
            quorum: Decimal::percent(80),
        },
        voting_period,
        init_funds,
        false,
        None,
        None,
    )?;

    // create proposal
    let proposal = pay_somebody_proposal();
    let res = app.execute_contract(
        Addr::unchecked(VOTER5),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;
    // Get the proposal id from the logs
    let proposal_id: u64 = parse_proposal_id(&res)?;
    let prop_status = |app: &App| -> anyhow::Result<Status> {
        let query_prop = QueryMsg::Proposal { proposal_id };
        let prop: ProposalResponse =
            app.wrap().query_wasm_smart(&flex_addr, &query_prop)?;
        Ok(prop.status)
    };
    assert_eq!(prop_status(&app)?, Status::Open);
    app.update_block(|block| block.height += 3);

    // reach 60% of yes votes, not enough to pass early (or late)
    let yes_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::Yes,
    };
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &yes_vote,
        &[],
    )?;
    // 9 of 15 is 60% absolute threshold, but less than 12 (80% quorum needed)
    assert_eq!(prop_status(&app)?, Status::Open);

    // add 3 weight no vote and we hit quorum and this passes
    let no_vote = ExecuteMsg::Vote {
        proposal_id,
        vote: Vote::No,
    };
    app.execute_contract(
        Addr::unchecked(VOTER3),
        flex_addr.clone(),
        &no_vote,
        &[],
    )?;
    assert_eq!(prop_status(&app)?, Status::Passed);
    Ok(())
}

#[test]
fn test_instantiate_with_invalid_deposit() -> TestResult {
    let mut app = App::default();

    let flex_id = app.store_code(contract_flex());

    let group_addr = instantiate_group(
        &mut app,
        vec![Member {
            addr: OWNER.to_string(),
            weight: 10,
        }],
    )?;

    // Instantiate with an invalid cw20 token.
    let instantiate = InstantiateMsg {
        reject_threshold: None,
        group_addr: group_addr.to_string(),
        threshold: Threshold::AbsoluteCount { weight: 10 },
        max_voting_period: Duration::Time(10),
        executor: None,
        proposal_deposit: Some(UncheckedDepositInfo {
            amount: Uint128::new(1),
            refund_failed_proposals: true,
            denom: UncheckedDenom::Cw20(group_addr.to_string()),
        }),
    };

    let err: ContractError = app
        .instantiate_contract(
            flex_id,
            Addr::unchecked(OWNER),
            &instantiate,
            &[],
            "Bad cw20",
            None,
        )
        .unwrap_err()
        .downcast()
        .unwrap();

    assert_eq!(err, ContractError::Deposit(DepositError::InvalidCw20 {}));

    // Instantiate with a zero amount.
    let instantiate = InstantiateMsg {
        reject_threshold: None,
        group_addr: group_addr.to_string(),
        threshold: Threshold::AbsoluteCount { weight: 10 },
        max_voting_period: Duration::Time(10),
        executor: None,
        proposal_deposit: Some(UncheckedDepositInfo {
            amount: Uint128::zero(),
            refund_failed_proposals: true,
            denom: UncheckedDenom::Native("native".to_string()),
        }),
    };

    let err: ContractError = app
        .instantiate_contract(
            flex_id,
            Addr::unchecked(OWNER),
            &instantiate,
            &[],
            "Bad cw20",
            None,
        )
        .unwrap_err()
        .downcast()
        .unwrap();

    assert_eq!(err, ContractError::Deposit(DepositError::ZeroDeposit {}));
    Ok(())
}

#[test]
fn test_cw20_proposal_deposit() -> TestResult {
    let mut app = App::default();

    let cw20_id = app.store_code(contract_cw20());

    let cw20_addr = app.instantiate_contract(
        cw20_id,
        Addr::unchecked(OWNER),
        &cw20_base::msg::InstantiateMsg {
            name: "Token".to_string(),
            symbol: "TOKEN".to_string(),
            decimals: 6,
            initial_balances: vec![
                Cw20Coin {
                    address: VOTER4.to_string(),
                    amount: Uint128::new(10),
                },
                Cw20Coin {
                    address: OWNER.to_string(),
                    amount: Uint128::new(10),
                },
            ],
            mint: None,
            marketing: None,
        },
        &[],
        "Token",
        None,
    )?;

    let (flex_addr, _) = setup_test_case(
        &mut app,
        Threshold::AbsoluteCount { weight: 10 },
        Duration::Height(10),
        vec![],
        true,
        None,
        Some(UncheckedDepositInfo {
            amount: Uint128::new(10),
            denom: UncheckedDenom::Cw20(cw20_addr.to_string()),
            refund_failed_proposals: true,
        }),
    )?;

    app.execute_contract(
        Addr::unchecked(VOTER4),
        cw20_addr.clone(),
        &cw20::Cw20ExecuteMsg::IncreaseAllowance {
            spender: flex_addr.to_string(),
            amount: Uint128::new(10),
            expires: None,
        },
        &[],
    )?;

    // Make a proposal that will pass.
    let proposal = text_proposal();
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Make sure the deposit was transfered.
    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr.clone(),
        &cw20::Cw20QueryMsg::Balance {
            address: VOTER4.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::zero());

    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr.clone(),
        &cw20::Cw20QueryMsg::Balance {
            address: flex_addr.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::new(10));

    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &ExecuteMsg::Execute { proposal_id: 1 },
        &[],
    )?;

    // Make sure the deposit was returned.
    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr.clone(),
        &cw20::Cw20QueryMsg::Balance {
            address: VOTER4.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::new(10));

    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr.clone(),
        &cw20::Cw20QueryMsg::Balance {
            address: flex_addr.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::zero());

    app.execute_contract(
        Addr::unchecked(OWNER),
        cw20_addr.clone(),
        &cw20::Cw20ExecuteMsg::IncreaseAllowance {
            spender: flex_addr.to_string(),
            amount: Uint128::new(10),
            expires: None,
        },
        &[],
    )?;

    // Make a proposal that fails.
    let proposal = text_proposal();
    app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[],
    )?;

    // Check that the deposit was transfered.
    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr.clone(),
        &cw20::Cw20QueryMsg::Balance {
            address: flex_addr.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::new(10));

    // Cast a no vote below the no threshold.
    app.execute_contract(
        Addr::unchecked(VOTER1),
        flex_addr.clone(),
        &ExecuteMsg::Vote {
            proposal_id: 2,
            vote: Vote::No,
        },
        &[],
    )?;

    // Expire the proposal.
    app.update_block(|b| b.height += 10);

    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &ExecuteMsg::Close { proposal_id: 2 },
        &[],
    )?;
    app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr,
        &ExecuteMsg::ClaimRefund { proposal_id: 2 },
        &[],
    )?;

    // Make sure the deposit was returned despite the proposal failing.
    let balance: cw20::BalanceResponse = app.wrap().query_wasm_smart(
        cw20_addr,
        &cw20::Cw20QueryMsg::Balance {
            address: OWNER.to_string(),
        },
    )?;
    assert_eq!(balance.balance, Uint128::new(10));
    Ok(())
}

#[test]
fn proposal_deposit_no_failed_refunds() -> TestResult {
    let mut app = App::default();

    let (flex_addr, _) = setup_test_case(
        &mut app,
        Threshold::AbsoluteCount { weight: 10 },
        Duration::Height(10),
        vec![],
        true,
        None,
        Some(UncheckedDepositInfo {
            amount: Uint128::new(10),
            denom: UncheckedDenom::Native("TOKEN".to_string()),
            refund_failed_proposals: false,
        }),
    )?;

    app.sudo(SudoMsg::Bank(BankSudo::Mint {
        to_address: OWNER.to_string(),
        amount: vec![Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    }))?;

    // Make a proposal that fails.
    let proposal = text_proposal();
    app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    )?;

    // Check that the deposit was transfered.
    let balance = app.wrap().query_balance(OWNER, "TOKEN".to_string())?;
    assert_eq!(balance.amount, Uint128::zero());

    // Fail the proposal.
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &ExecuteMsg::Vote {
            proposal_id: 1,
            vote: Vote::No,
        },
        &[],
    )?;

    // Check that the deposit wasn't returned.
    let balance = app.wrap().query_balance(OWNER, "TOKEN".to_string())?;
    assert_eq!(balance.amount, Uint128::zero());
    Ok(())
}

#[test]
fn test_native_proposal_deposit() -> TestResult {
    let mut app = App::default();

    app.sudo(SudoMsg::Bank(BankSudo::Mint {
        to_address: VOTER4.to_string(),
        amount: vec![Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    }))?;

    app.sudo(SudoMsg::Bank(BankSudo::Mint {
        to_address: OWNER.to_string(),
        amount: vec![Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    }))?;

    let (flex_addr, _) = setup_test_case(
        &mut app,
        Threshold::AbsoluteCount { weight: 10 },
        Duration::Height(10),
        vec![],
        true,
        None,
        Some(UncheckedDepositInfo {
            amount: Uint128::new(10),
            denom: UncheckedDenom::Native("TOKEN".to_string()),
            refund_failed_proposals: true,
        }),
    )?;

    // Make a proposal that will pass.
    let proposal = text_proposal();
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &proposal,
        &[Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    )?;

    // Make sure the deposit was transfered.
    let balance = app.wrap().query_balance(flex_addr.clone(), "TOKEN")?;
    assert_eq!(balance.amount, Uint128::new(10));

    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &ExecuteMsg::Execute { proposal_id: 1 },
        &[],
    )?;

    // Make sure the deposit was returned.
    let balance = app.wrap().query_balance(VOTER4, "TOKEN")?;
    assert_eq!(balance.amount, Uint128::new(10));

    // Make a proposal that fails.
    let proposal = text_proposal();
    app.execute_contract(
        Addr::unchecked(OWNER),
        flex_addr.clone(),
        &proposal,
        &[Coin {
            amount: Uint128::new(10),
            denom: "TOKEN".to_string(),
        }],
    )?;

    let balance = app.wrap().query_balance(flex_addr.clone(), "TOKEN")?;
    assert_eq!(balance.amount, Uint128::new(10));

    // Fail the proposal.
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex_addr.clone(),
        &ExecuteMsg::Vote {
            proposal_id: 2,
            vote: Vote::No,
        },
        &[],
    )?;

    app.update_block(|b| b.height += 10);
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER4),
            flex_addr.clone(),
            &ExecuteMsg::Close { proposal_id: 2 },
            &[],
        )
        .unwrap_err();
    assert_eq!(ContractError::WrongCloseStatus {}, err.downcast().unwrap());

    app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex_addr,
        &ExecuteMsg::ClaimRefund { proposal_id: 2 },
        &[],
    )?;
    // Make sure the deposit was returned despite the proposal failing.
    let balance = app.wrap().query_balance(OWNER, "TOKEN")?;
    assert_eq!(balance.amount, Uint128::new(10));
    Ok(())
}

#[test]
fn passing_takes_precedence_until_yes_weight_drops() -> TestResult {
    let mut app = mock_app(&[]);
    let group = instantiate_group(
        &mut app,
        [VOTER1, VOTER2, VOTER3, VOTER4]
            .into_iter()
            .map(|voter| member(voter, 1))
            .collect(),
    )?;
    app.update_block(next_block);
    let contract = instantiate_flex(
        &mut app,
        group,
        Threshold::AbsoluteCount { weight: 2 },
        Duration::Height(10),
        None,
        None,
    )?;
    let proposal = app.execute_contract(
        Addr::unchecked(VOTER1),
        contract.clone(),
        &text_proposal(),
        &[],
    )?;
    let proposal_id = parse_proposal_id(&proposal)?;

    for (sender, vote) in [(VOTER2, Vote::Yes), (VOTER3, Vote::No)] {
        app.execute_contract(
            Addr::unchecked(sender),
            contract.clone(),
            &ExecuteMsg::Vote { proposal_id, vote },
            &[],
        )?;
    }
    let passed: ProposalResponse = app
        .wrap()
        .query_wasm_smart(&contract, &QueryMsg::Proposal { proposal_id })?;
    assert_eq!(passed.status, Status::Passed);

    app.execute_contract(
        Addr::unchecked(VOTER4),
        contract.clone(),
        &ExecuteMsg::Vote {
            proposal_id,
            vote: Vote::No,
        },
        &[],
    )?;
    let still_passed: ProposalResponse = app
        .wrap()
        .query_wasm_smart(&contract, &QueryMsg::Proposal { proposal_id })?;
    assert_eq!(still_passed.status, Status::Passed);
    let vote = app.execute_contract(
        Addr::unchecked(VOTER2),
        contract.clone(),
        &ExecuteMsg::Vote {
            proposal_id,
            vote: Vote::Abstain,
        },
        &[],
    )?;
    assert_eq!(
        vote.custom_attrs(1),
        [
            ("action", "vote"),
            ("sender", VOTER2),
            ("proposal_id", proposal_id.to_string().as_str()),
            ("status", "Rejected"),
            ("vote", "abstain"),
            ("previous_vote", "yes"),
            ("weight", "1"),
            ("yes_weight", "1"),
            ("no_weight", "2"),
            ("rejected_by", "no_threshold"),
        ],
    );
    for query in [
        QueryMsg::ListProposals {
            start_after: None,
            limit: None,
        },
        QueryMsg::ReverseProposals {
            start_before: None,
            limit: None,
        },
    ] {
        let result: ProposalListResponse =
            app.wrap().query_wasm_smart(&contract, &query)?;
        assert_eq!(result.proposals[0].status, Status::Rejected);
    }
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER1),
            contract,
            &ExecuteMsg::Execute { proposal_id },
            &[],
        )
        .unwrap_err();
    assert_eq!(
        ContractError::WrongExecuteStatus {},
        err.downcast().unwrap()
    );
    Ok(())
}

#[test]
fn expired_proposals_accept_only_no_while_passed() -> TestResult {
    let mut app = mock_app(&[]);
    let group = instantiate_group(
        &mut app,
        [VOTER1, VOTER2, VOTER3]
            .into_iter()
            .map(|voter| member(voter, 1))
            .collect(),
    )?;
    app.update_block(next_block);
    let duration = Duration::Height(10);
    let contract = instantiate_flex(
        &mut app,
        group,
        Threshold::AbsoluteCount { weight: 2 },
        duration,
        None,
        None,
    )?;
    let cast = |app: &mut App, sender, proposal_id, vote| {
        app.execute_contract(
            Addr::unchecked(sender),
            contract.clone(),
            &ExecuteMsg::Vote { proposal_id, vote },
            &[],
        )
    };
    let status = |app: &App, proposal_id| -> anyhow::Result<Status> {
        let response: ProposalResponse = app
            .wrap()
            .query_wasm_smart(&contract, &QueryMsg::Proposal { proposal_id })?;
        Ok(response.status)
    };

    for proposal_id in 1..=3 {
        let receipt = app.execute_contract(
            Addr::unchecked(VOTER1),
            contract.clone(),
            &text_proposal(),
            &[],
        )?;
        assert_eq!(parse_proposal_id(&receipt)?, proposal_id);
        if proposal_id != 3 {
            cast(&mut app, VOTER2, proposal_id, Vote::Yes)?;
        }
    }
    app.update_block(expire(duration));

    for vote in [Vote::Yes, Vote::Abstain, Vote::Veto] {
        let err = cast(&mut app, VOTER3, 1, vote).unwrap_err();
        assert_eq!(ContractError::Expired {}, err.downcast().unwrap());
    }
    let err = cast(&mut app, VOTER3, 3, Vote::No).unwrap_err();
    assert_eq!(ContractError::Expired {}, err.downcast().unwrap());

    cast(&mut app, VOTER3, 1, Vote::No)?;
    assert_eq!(status(&app, 1)?, Status::Passed);
    let result = cast(&mut app, VOTER1, 1, Vote::No)?;
    assert_eq!(
        result.custom_attrs(1),
        [
            ("action", "vote"),
            ("sender", VOTER1),
            ("proposal_id", "1"),
            ("status", "Rejected"),
            ("vote", "no"),
            ("previous_vote", "yes"),
            ("weight", "1"),
            ("yes_weight", "1"),
            ("no_weight", "2"),
            ("rejected_by", "no_threshold"),
        ],
    );
    assert_eq!(status(&app, 1)?, Status::Rejected);
    let err = cast(&mut app, VOTER1, 1, Vote::Yes).unwrap_err();
    assert_eq!(ContractError::NotOpen {}, err.downcast().unwrap());

    let result = cast(&mut app, VOTER1, 2, Vote::No)?;
    assert_eq!(status(&app, 2)?, Status::Rejected);
    assert!(!result
        .custom_attrs(1)
        .iter()
        .any(|attr| attr.key == "rejected_by"));
    let err = cast(&mut app, VOTER3, 2, Vote::No).unwrap_err();
    assert_eq!(ContractError::NotOpen {}, err.downcast().unwrap());
    Ok(())
}

#[test]
fn migration_checks_state_before_writing() -> TestResult {
    use cosmwasm_std::testing::{mock_env, mock_info, MockApi};
    use cosmwasm_std::{DepsMut, MemoryStorage};

    use crate::msg::MigrateMsg;
    use crate::state::{CONFIG, MIGRATION_CURSOR};

    let mut app = mock_app(&[]);
    let group = instantiate_group(&mut app, vec![member(VOTER1, 3)])?;
    let api = MockApi::default();
    let mut storage = MemoryStorage::new();
    let mut deps = DepsMut {
        storage: &mut storage,
        api: &api,
        querier: app.wrap(),
    };
    let env = mock_env();

    instantiate(
        deps.branch(),
        env.clone(),
        mock_info(VOTER1, &[]),
        InstantiateMsg {
            group_addr: group.to_string(),
            threshold: Threshold::AbsoluteCount { weight: 2 },
            reject_threshold: None,
            max_voting_period: Duration::Height(10),
            executor: None,
            proposal_deposit: None,
        },
    )?;
    MIGRATION_CURSOR.remove(deps.storage);
    let config = deps.storage.get(b"config");

    for (name, version, reject_threshold, error) in [
        (
            "other-contract",
            "1.0.1",
            2,
            "Cannot migrate from other-contract",
        ),
        (
            CONTRACT_NAME,
            CONTRACT_VERSION,
            2,
            "Cannot migrate from the same version",
        ),
        (
            CONTRACT_NAME,
            "9.0.0",
            2,
            "Cannot migrate from newer version",
        ),
        (CONTRACT_NAME, "invalid", 2, "Semver"),
        (CONTRACT_NAME, "2.0.1", 2, "Unsupported migration"),
        (CONTRACT_NAME, "1.0.1", 0, "weight"),
        (CONTRACT_NAME, "1.0.1", 4, "weight"),
    ] {
        cw2::set_contract_version(deps.storage, name, version)?;
        let before = cw2::get_contract_version(deps.storage)?;
        let err =
            migrate(deps.branch(), env.clone(), MigrateMsg { reject_threshold })
                .unwrap_err();
        assert!(err.to_string().contains(error), "{err}");
        assert_eq!(cw2::get_contract_version(deps.storage)?, before);
        assert_eq!(MIGRATION_CURSOR.may_load(deps.storage)?, None);
        assert_eq!(deps.storage.get(b"config"), config);
    }

    let result = migrate(
        deps.branch(),
        env,
        MigrateMsg {
            reject_threshold: 3,
        },
    )?;
    assert_eq!(
        cw2::get_contract_version(deps.storage)?.version,
        CONTRACT_VERSION
    );
    assert_eq!(CONFIG.load(deps.storage)?.reject_threshold, 3);
    assert_eq!(MIGRATION_CURSOR.load(deps.storage)?, 1);
    assert_eq!(
        result.attributes,
        [
            ("action", "migrate"),
            ("from_version", "1.0.1"),
            ("to_version", CONTRACT_VERSION),
            ("reject_threshold", "3"),
        ]
        .map(|(key, value)| cosmwasm_std::attr(key, value)),
    );
    Ok(())
}

#[test]
fn close_refunds_legacy_passed_proposal_rejected_by_migration() -> TestResult {
    use cosmwasm_std::testing::{mock_dependencies, mock_env, mock_info};
    use cw20::Denom;
    use cw3::{DepositInfo, Proposal, Votes};
    use cw3_fixed_multisig::state::PROPOSALS;

    use crate::state::{
        Config, FinalOutcome, CONFIG, OPEN_IDS, PROPOSAL_STATES,
    };

    let mut deps = mock_dependencies();
    let env = mock_env();
    let proposal = Proposal {
        title: "Legacy proposal".into(),
        description: "Passed under the previous yes requirement".into(),
        start_height: env.block.height - 2,
        expires: Expiration::AtHeight(env.block.height - 1),
        msgs: vec![],
        status: cw3::Status::Passed,
        threshold: Threshold::AbsoluteCount { weight: 2 },
        total_weight: 7,
        votes: Votes {
            yes: 2,
            no: 3,
            abstain: 0,
            veto: 0,
        },
        proposer: Addr::unchecked(VOTER1),
        deposit: Some(DepositInfo {
            denom: Denom::Native("TOKEN".into()),
            amount: Uint128::new(10),
            refund_failed_proposals: true,
        }),
    };
    PROPOSALS.save(deps.as_mut().storage, 1, &proposal)?;
    CONFIG.save(
        deps.as_mut().storage,
        &Config {
            group_addr: cw4::Cw4Contract(Addr::unchecked("group")),
            threshold: Threshold::AbsoluteCount { weight: 3 },
            reject_threshold: 3,
            max_voting_period: Duration::Height(10),
            executor: None,
            proposal_deposit: None,
        },
    )?;
    OPEN_IDS.save(deps.as_mut().storage, &vec![])?;

    let sender = mock_info(VOTER2, &[]);
    let response = exec_close(deps.as_mut(), env.clone(), sender.clone(), 1)?;
    assert!(response.messages.is_empty());
    let refund = execute(
        deps.as_mut(),
        env.clone(),
        sender.clone(),
        ExecuteMsg::ClaimRefund { proposal_id: 1 },
    )?;
    assert_eq!(
        refund.messages[0].msg,
        CosmosMsg::Bank(BankMsg::Send {
            to_address: VOTER1.into(),
            amount: coins(10, "TOKEN")
        }),
    );
    assert_eq!(
        PROPOSAL_STATES
            .load(deps.as_ref().storage, 1)?
            .final_outcome,
        Some(FinalOutcome::Rejected)
    );
    assert_eq!(
        exec_close(deps.as_mut(), env, sender, 1).unwrap_err(),
        ContractError::WrongCloseStatus {},
    );
    Ok(())
}

#[test]
fn rejection_commits_before_an_explicit_refund_claim() -> TestResult {
    let deposit = coins(10, "TOKEN");
    let mut app = mock_app(&deposit);
    app.sudo(SudoMsg::Bank(BankSudo::Mint {
        to_address: VOTER4.into(),
        amount: deposit.clone(),
    }))?;
    let period = Duration::Height(10);
    let (contract, _) = setup_test_case(
        &mut app,
        Threshold::AbsoluteCount { weight: 10 },
        period,
        vec![],
        false,
        None,
        Some(UncheckedDepositInfo {
            amount: Uint128::new(10),
            denom: UncheckedDenom::Native("TOKEN".into()),
            refund_failed_proposals: true,
        }),
    )?;

    let owner = Addr::unchecked(OWNER);
    let voter = Addr::unchecked(VOTER4);
    let caller = Addr::unchecked(SOMEBODY);
    let proposal = app.execute_contract(
        owner.clone(),
        contract.clone(),
        &text_proposal(),
        &deposit,
    )?;
    let proposal_id = parse_proposal_id(&proposal)?;
    app.execute_contract(
        voter.clone(),
        contract.clone(),
        &ExecuteMsg::Vote {
            proposal_id,
            vote: Vote::Yes,
        },
        &[],
    )?;

    // Spend the escrow through a separate, passed proposal.
    let spend = app.execute_contract(
        voter.clone(),
        contract.clone(),
        &ExecuteMsg::Propose {
            title: "Spend contract balance".into(),
            description: "".into(),
            msgs: vec![BankMsg::Send {
                to_address: caller.to_string(),
                amount: deposit.clone(),
            }
            .into()],
            latest: None,
        },
        &deposit,
    )?;
    app.execute_contract(
        caller.clone(),
        contract.clone(),
        &ExecuteMsg::Execute {
            proposal_id: parse_proposal_id(&spend)?,
        },
        &[],
    )?;
    app.update_block(expire(period));

    app.execute_contract(
        voter,
        contract.clone(),
        &ExecuteMsg::Vote {
            proposal_id,
            vote: Vote::No,
        },
        &[],
    )?;
    let proposal: ProposalResponse = app
        .wrap()
        .query_wasm_smart(&contract, &QueryMsg::Proposal { proposal_id })?;
    assert_eq!(proposal.status, Status::Rejected);

    let claim = ExecuteMsg::ClaimRefund { proposal_id };
    app.execute_contract(caller.clone(), contract.clone(), &claim, &[])
        .unwrap_err();
    let rejected: ProposalResponse = app
        .wrap()
        .query_wasm_smart(&contract, &QueryMsg::Proposal { proposal_id })?;
    assert_eq!(rejected.status, Status::Rejected);
    assert_eq!(
        app.wrap().query_balance(&owner, "TOKEN")?.amount,
        Uint128::zero()
    );

    app.send_tokens(caller.clone(), contract.clone(), &deposit)?;
    app.execute_contract(caller.clone(), contract.clone(), &claim, &[])?;
    assert_eq!(app.wrap().query_balance(&owner, "TOKEN")?, deposit[0]);
    let err = app
        .execute_contract(caller, contract, &claim, &[])
        .unwrap_err();
    assert_eq!(
        ContractError::NoPendingRefund { proposal_id },
        err.downcast().unwrap()
    );
    assert_eq!(app.wrap().query_balance(owner, "TOKEN")?, deposit[0]);
    Ok(())
}

#[test]
fn readme_instantiate_examples_work() -> TestResult {
    use cosmwasm_std::from_json;

    let readme = include_str!("../README.md");
    let section = readme.split_once("### Instantiate").unwrap().1;
    let section = section.split_once("### Execute").unwrap().0;
    let examples: Vec<_> = section.split("```json\n").skip(1).collect();
    assert_eq!(examples.len(), 3);
    let mut app = mock_app(&[]);
    let group = instantiate_group(
        &mut app,
        vec![member(VOTER1, 1), member(VOTER2, 1), member(VOTER3, 1)],
    )?;
    let code = app.store_code(contract_flex());
    for (index, example) in examples.into_iter().enumerate() {
        let json = example.split_once("```").unwrap().0;
        let mut msg: InstantiateMsg = from_json(json)?;
        msg.group_addr = group.to_string();
        let address = app.instantiate_contract(
            code,
            Addr::unchecked(VOTER1),
            &msg,
            &[],
            format!("readme-{index}"),
            None,
        )?;
        let threshold: u64 = app
            .wrap()
            .query_wasm_smart(address, &QueryMsg::RejectThreshold {})?;
        assert_eq!(threshold, 2);
    }
    Ok(())
}

#[test]
fn migration_carries_unpaid_rejection_refunds_without_paying_twice() -> TestResult
{
    use crate::msg::MigrateMsg;
    use crate::state::{PENDING_REFUNDS, PROPOSAL_STATES};
    use cosmwasm_std::testing::{mock_env, mock_info, MockApi};
    use cosmwasm_std::{DepsMut, MemoryStorage};
    use cw20::Denom;
    use cw3::{DepositInfo, Proposal, Votes};
    use cw3_fixed_multisig::state::{PROPOSALS, PROPOSAL_COUNT};

    let mut app = mock_app(&[]);
    let group = instantiate_group(&mut app, vec![member(VOTER1, 3)])?;
    let mut storage = MemoryStorage::new();
    let mut deps = DepsMut {
        storage: &mut storage,
        api: &MockApi::default(),
        querier: app.wrap(),
    };
    let env = mock_env();
    instantiate(
        deps.branch(),
        env.clone(),
        mock_info(VOTER1, &[]),
        InstantiateMsg {
            group_addr: group.to_string(),
            threshold: Threshold::AbsoluteCount { weight: 2 },
            reject_threshold: None,
            max_voting_period: Duration::Height(10),
            executor: None,
            proposal_deposit: Some(UncheckedDepositInfo {
                denom: UncheckedDenom::Native("TOKEN".into()),
                amount: Uint128::new(10),
                refund_failed_proposals: true,
            }),
        },
    )?;
    cw2::set_contract_version(deps.storage, CONTRACT_NAME, "1.0.1")?;

    let rejected = Proposal {
        title: "Legacy vote".into(),
        description: "".into(),
        start_height: env.block.height - 2,
        expires: Expiration::AtHeight(env.block.height - 1),
        msgs: vec![],
        status: cw3::Status::Rejected,
        threshold: Threshold::AbsoluteCount { weight: 2 },
        total_weight: 3,
        votes: Votes {
            yes: 1,
            no: 2,
            abstain: 0,
            veto: 0,
        },
        proposer: Addr::unchecked(VOTER1),
        deposit: Some(DepositInfo {
            denom: Denom::Native("TOKEN".into()),
            amount: Uint128::new(10),
            refund_failed_proposals: true,
        }),
    };
    let cases = [
        (rejected.clone(), true),
        (
            Proposal {
                expires: Expiration::AtHeight(env.block.height + 1),
                ..rejected.clone()
            },
            true,
        ),
        // This proposal could have been closed and refunded with legacy code.
        (
            Proposal {
                votes: Votes::yes(1),
                ..rejected.clone()
            },
            false,
        ),
        (
            Proposal {
                deposit: None,
                ..rejected.clone()
            },
            false,
        ),
        (
            Proposal {
                status: cw3::Status::Executed,
                ..rejected.clone()
            },
            false,
        ),
        (
            Proposal {
                votes: Votes::yes(1),
                expires: Expiration::AtHeight(rejected.start_height),
                ..rejected.clone()
            },
            true,
        ),
        // This quorum tally rejects only when evaluated at expiry.
        (
            Proposal {
                threshold: Threshold::ThresholdQuorum {
                    threshold: Decimal::percent(50),
                    quorum: Decimal::percent(20),
                },
                total_weight: 7,
                votes: Votes {
                    yes: 1,
                    no: 2,
                    abstain: 0,
                    veto: 0,
                },
                ..rejected.clone()
            },
            false,
        ),
    ];
    for (id, (proposal, _)) in (1..).zip(&cases) {
        PROPOSALS.save(deps.storage, id, proposal)?;
    }
    let result = migrate(
        deps.branch(),
        env.clone(),
        MigrateMsg {
            reject_threshold: 2,
        },
    )?;
    assert!(result.messages.is_empty());

    PROPOSAL_COUNT.save(deps.storage, &(cases.len() as u64))?;
    assert!(!PENDING_REFUNDS.has(deps.storage, 1));
    execute(
        deps.branch(),
        env.clone(),
        mock_info(SOMEBODY, &[]),
        ExecuteMsg::MigrateProposals { limit: 10 },
    )?;
    for (id, (_, pending)) in (1..).zip(cases) {
        assert!(!PROPOSALS.has(deps.storage, id));
        assert!(PROPOSAL_STATES.has(deps.storage, id));
        assert_eq!(
            PENDING_REFUNDS.has(deps.storage, id),
            pending,
            "proposal {id}"
        );
    }
    let claim = execute(
        deps.branch(),
        env.clone(),
        mock_info(SOMEBODY, &[]),
        ExecuteMsg::ClaimRefund { proposal_id: 1 },
    )?;
    assert_eq!(
        claim.messages[0].msg,
        CosmosMsg::Bank(BankMsg::Send {
            to_address: VOTER1.into(),
            amount: coins(10, "TOKEN"),
        })
    );
    assert_eq!(
        execute(
            deps.branch(),
            env,
            mock_info(SOMEBODY, &[]),
            ExecuteMsg::ClaimRefund { proposal_id: 1 }
        )
        .unwrap_err(),
        ContractError::NoPendingRefund { proposal_id: 1 },
    );
    Ok(())
}

fn config_proposal(
    app: &mut App,
    flex: &Addr,
    update: crate::msg::ConfigUpdate,
) -> anyhow::Result<u64> {
    let message = cosmwasm_std::WasmMsg::Execute {
        contract_addr: flex.to_string(),
        msg: cosmwasm_std::to_json_binary(&ExecuteMsg::UpdateConfig(update))?,
        funds: vec![],
    };
    let response = app.execute_contract(
        Addr::unchecked(VOTER4),
        flex.clone(),
        &ExecuteMsg::Propose {
            title: "Change config".into(),
            description: String::new(),
            msgs: vec![message.into()],
            latest: None,
        },
        &[],
    )?;
    parse_proposal_id(&response)
}

#[test]
fn update_config_requires_a_self_proposal_and_refuses_deadlocks() -> TestResult {
    use crate::msg::ConfigUpdate;
    use crate::state::{Config, Executor};

    let mut app = mock_app(&[]);
    let (flex, _) =
        setup_test_case_fixed(&mut app, 4, Duration::Time(7200), vec![], false)?;
    let config = |app: &App| {
        app.wrap()
            .query_wasm_smart::<Config>(&flex, &QueryMsg::Config {})
    };
    let original = config(&app)?;
    let err = app
        .execute_contract(
            Addr::unchecked(VOTER4),
            flex.clone(),
            &ExecuteMsg::UpdateConfig(ConfigUpdate {
                threshold: Some(5),
                ..Default::default()
            }),
            &[],
        )
        .unwrap_err();
    assert_eq!(
        err.downcast::<ContractError>()?,
        ContractError::Unauthorized {}
    );

    for (update, error) in [
        (
            ConfigUpdate {
                threshold: Some(24),
                ..Default::default()
            },
            "Not possible to reach required (passing) weight",
        ),
        (
            ConfigUpdate {
                reject_threshold: Some(0),
                ..Default::default()
            },
            "Required weight cannot be zero",
        ),
        (
            ConfigUpdate {
                reject_threshold: Some(24),
                ..Default::default()
            },
            "Not possible to reach required (passing) weight",
        ),
        (
            ConfigUpdate {
                max_voting_period: Some(Duration::Time(3599)),
                ..Default::default()
            },
            "Voting period",
        ),
        (
            ConfigUpdate {
                max_voting_period: Some(Duration::Height(1799)),
                ..Default::default()
            },
            "Voting period",
        ),
        (
            ConfigUpdate {
                executor: Some(Some(Executor::Only(Addr::unchecked(SOMEBODY)))),
                ..Default::default()
            },
            "Fixed executor must be a group member",
        ),
    ] {
        let proposal_id = config_proposal(&mut app, &flex, update)?;
        let err = app
            .execute_contract(
                Addr::unchecked(VOTER4),
                flex.clone(),
                &ExecuteMsg::Execute { proposal_id },
                &[],
            )
            .unwrap_err();
        assert!(err.root_cause().to_string().contains(error), "{err:#}");
        assert_eq!(config(&app)?, original);
        let proposal: ProposalResponse = app
            .wrap()
            .query_wasm_smart(&flex, &QueryMsg::Proposal { proposal_id })?;
        assert_eq!(proposal.status, Status::Passed);
    }

    let proposal_id = config_proposal(
        &mut app,
        &flex,
        ConfigUpdate {
            threshold: Some(5),
            max_voting_period: Some(Duration::Height(1800)),
            reject_threshold: Some(6),
            executor: Some(Some(Executor::Member)),
            proposal_deposit: Some(Some(UncheckedDepositInfo {
                denom: UncheckedDenom::Native("TOKEN".into()),
                amount: Uint128::new(1),
                refund_failed_proposals: true,
            })),
        },
    )?;
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex.clone(),
        &ExecuteMsg::Execute { proposal_id },
        &[],
    )?;
    let updated = config(&app)?;
    assert_eq!(updated.threshold, Threshold::AbsoluteCount { weight: 5 });
    assert_eq!(updated.reject_threshold, 6);
    assert_eq!(updated.max_voting_period, Duration::Height(1800));
    assert_eq!(updated.executor, Some(Executor::Member));
    assert!(updated.proposal_deposit.is_some());

    let patch: ExecuteMsg = cosmwasm_std::from_json(
        br#"{"update_config":{"executor":null,"proposal_deposit":null}}"#,
    )?;
    assert_eq!(
        patch,
        ExecuteMsg::UpdateConfig(ConfigUpdate {
            executor: Some(None),
            proposal_deposit: Some(None),
            ..Default::default()
        })
    );
    Ok(())
}

#[test]
fn real_cw4_hook_rolls_back_invalid_member_updates() -> TestResult {
    use crate::msg::ConfigUpdate;
    use crate::state::Executor;

    let mut app = mock_app(&[]);
    let (flex, group) =
        setup_test_case_fixed(&mut app, 4, Duration::Time(3600), vec![], false)?;
    let owner = Addr::unchecked(OWNER);
    app.execute_contract(
        owner.clone(),
        group.clone(),
        &Cw4ExecuteMsg::AddHook {
            addr: flex.to_string(),
        },
        &[],
    )?;
    let proposal_id = config_proposal(
        &mut app,
        &flex,
        ConfigUpdate {
            reject_threshold: Some(10),
            executor: Some(Some(Executor::Only(Addr::unchecked(VOTER4)))),
            ..Default::default()
        },
    )?;
    app.execute_contract(
        Addr::unchecked(VOTER4),
        flex.clone(),
        &ExecuteMsg::Execute { proposal_id },
        &[],
    )?;
    let voters = |app: &App| {
        app.wrap().query_wasm_smart::<VoterListResponse>(
            &flex,
            &QueryMsg::ListVoters {
                start_after: None,
                limit: None,
            },
        )
    };
    let initial = voters(&app)?;
    for (remove, error) in [
        (
            vec![OWNER, VOTER1, VOTER2, VOTER3, VOTER4, VOTER5],
            "At least one voting member",
        ),
        (
            vec![VOTER3, VOTER4, VOTER5],
            "Not possible to reach required (passing) weight",
        ),
        (
            vec![VOTER2, VOTER4, VOTER5],
            "Not possible to reach required (passing) weight",
        ),
        (vec![VOTER4], "Fixed executor must be a group member"),
    ] {
        let msg = cw4_group::msg::ExecuteMsg::UpdateMembers {
            remove: remove.into_iter().map(str::to_owned).collect(),
            add: vec![],
        };
        let err = app
            .execute_contract(owner.clone(), group.clone(), &msg, &[])
            .unwrap_err();
        assert!(err.root_cause().to_string().contains(error), "{err:#}");
        assert_eq!(voters(&app)?, initial);
    }
    app.execute_contract(
        owner,
        group,
        &cw4_group::msg::ExecuteMsg::UpdateMembers {
            remove: vec![VOTER1.into()],
            add: vec![],
        },
        &[],
    )?;
    assert_eq!(voters(&app)?.voters.len(), initial.voters.len() - 1);
    Ok(())
}

#[test]
fn current_membership_and_threshold_apply_to_open_proposals() -> TestResult {
    use crate::msg::ConfigUpdate;
    use crate::state::Executor;

    let mut app = mock_app(&[]);
    let group = instantiate_group(
        &mut app,
        [VOTER1, VOTER2, VOTER3, VOTER4, VOTER5, OWNER, SOMEBODY]
            .into_iter()
            .map(|voter| member(voter, 1))
            .collect(),
    )?;
    let flex = instantiate_flex(
        &mut app,
        group.clone(),
        Threshold::AbsoluteCount { weight: 3 },
        Duration::Time(3600),
        Some(Executor::Member),
        None,
    )?;
    app.execute_contract(
        Addr::unchecked(OWNER),
        group.clone(),
        &Cw4ExecuteMsg::AddHook {
            addr: flex.to_string(),
        },
        &[],
    )?;
    let receipt = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex.clone(),
        &text_proposal(),
        &[],
    )?;
    let proposal_id = parse_proposal_id(&receipt)?;
    let vote = |app: &mut App, voter, proposal_id, vote| {
        app.execute_contract(
            Addr::unchecked(voter),
            flex.clone(),
            &ExecuteMsg::Vote { proposal_id, vote },
            &[],
        )
    };
    let execute = |app: &mut App, sender, proposal_id| {
        app.execute_contract(
            Addr::unchecked(sender),
            flex.clone(),
            &ExecuteMsg::Execute { proposal_id },
            &[],
        )
    };
    let proposal = |app: &App, proposal_id| {
        app.wrap().query_wasm_smart::<ProposalResponse>(
            &flex,
            &QueryMsg::Proposal { proposal_id },
        )
    };

    // Alice's approval survives her removal. Bob and Carol can still reach three.
    app.execute_contract(
        Addr::unchecked(OWNER),
        group.clone(),
        &cw4_group::msg::ExecuteMsg::UpdateMembers {
            remove: vec![VOTER1.into()],
            add: vec![member(NEWBIE, 1)],
        },
        &[],
    )?;
    assert_eq!(
        vote(&mut app, VOTER1, proposal_id, Vote::No)
            .unwrap_err()
            .downcast::<ContractError>()?,
        ContractError::Unauthorized {}
    );
    vote(&mut app, VOTER2, proposal_id, Vote::Yes)?;
    vote(&mut app, VOTER3, proposal_id, Vote::Yes)?;
    assert_eq!(proposal(&app, proposal_id)?.status, Status::Passed);
    assert_eq!(
        execute(&mut app, VOTER1, proposal_id)
            .unwrap_err()
            .downcast::<ContractError>()?,
        ContractError::Unauthorized {}
    );

    let change = config_proposal(
        &mut app,
        &flex,
        ConfigUpdate {
            threshold: Some(4),
            ..Default::default()
        },
    )?;
    vote(&mut app, VOTER2, change, Vote::Yes)?;
    vote(&mut app, VOTER3, change, Vote::Yes)?;
    execute(&mut app, VOTER4, change)?;
    assert_eq!(proposal(&app, change)?.status, Status::Executed);
    assert_eq!(proposal(&app, proposal_id)?.status, Status::Open);

    app.execute_contract(
        Addr::unchecked(OWNER),
        group,
        &cw4_group::msg::ExecuteMsg::UpdateMembers {
            remove: vec![],
            add: vec![member(VOTER2, 2)],
        },
        &[],
    )?;
    assert_eq!(proposal(&app, proposal_id)?.state.votes.yes, 3);
    vote(&mut app, NEWBIE, proposal_id, Vote::Yes)?;
    let passed = proposal(&app, proposal_id)?;
    assert_eq!(passed.status, Status::Passed);
    assert_eq!(passed.state.votes.yes, 4);
    for voter in [VOTER1, VOTER2] {
        assert_eq!(
            passed
                .state
                .ballots
                .iter()
                .find(|ballot| ballot.voter == voter)
                .unwrap()
                .weight,
            1
        );
    }
    execute(&mut app, NEWBIE, proposal_id)?;
    assert_eq!(proposal(&app, proposal_id)?.status, Status::Executed);
    Ok(())
}

#[test]
fn repropose_links_expired_proposals_to_one_immutable_body() -> TestResult {
    use crate::state::{FinalOutcome, ProposalBody, PROPOSAL_BODIES};

    let mut app = mock_app(&[]);
    let duration = Duration::Time(3600);
    let (flex, _) = setup_test_case_fixed(&mut app, 4, duration, vec![], false)?;
    let receipt = app.execute_contract(
        Addr::unchecked(VOTER1),
        flex.clone(),
        &pay_somebody_proposal(),
        &[],
    )?;
    let first = parse_proposal_id(&receipt)?;
    let proposal = |app: &App, proposal_id| {
        app.wrap().query_wasm_smart::<ProposalResponse>(
            &flex,
            &QueryMsg::Proposal { proposal_id },
        )
    };
    let body = |app: &App, proposal_id| {
        app.wrap().query_wasm_smart::<ProposalBody>(
            &flex,
            &QueryMsg::ProposalBody { proposal_id },
        )
    };
    let repropose = |app: &mut App, sender, proposal_id| {
        app.execute_contract(
            Addr::unchecked(sender),
            flex.clone(),
            &ExecuteMsg::Repropose { proposal_id },
            &[],
        )
    };

    let err = repropose(&mut app, VOTER2, first).unwrap_err();
    assert_eq!(
        err.downcast::<ContractError>()?,
        ContractError::CannotRepropose {}
    );
    app.update_block(expire(duration));
    assert_eq!(proposal(&app, first)?.status, Status::Expired);
    let err = repropose(&mut app, SOMEBODY, first).unwrap_err();
    assert_eq!(
        err.downcast::<ContractError>()?,
        ContractError::Unauthorized {}
    );
    let second = parse_proposal_id(&repropose(&mut app, VOTER2, first)?)?;
    let old = proposal(&app, first)?;
    let new = proposal(&app, second)?;
    assert_eq!(old.state.final_outcome, Some(FinalOutcome::Rejected));
    assert!(old.state.rejected_by_expiry);
    assert_eq!(old.state.restarted_as, Some(second));
    assert_eq!(old.state.votes.yes, 1);
    assert_eq!(new.state.restarts, Some(first));
    assert_eq!(new.state.body_id, first);
    assert_eq!(new.state.expires, duration.after(&app.block_info()));
    assert_eq!(new.state.votes.yes, 0);
    assert!(new.state.ballots.is_empty());
    assert_eq!(body(&app, first)?, body(&app, second)?);
    assert!(app
        .wrap()
        .query_wasm_raw(&flex, PROPOSAL_BODIES.key(second).to_vec())?
        .is_none());
    let err = repropose(&mut app, VOTER2, first).unwrap_err();
    assert_eq!(
        err.downcast::<ContractError>()?,
        ContractError::AlreadyReproposed {
            proposal_id: second
        }
    );

    app.update_block(expire(duration));
    app.execute_contract(
        Addr::unchecked(SOMEBODY),
        flex.clone(),
        &ExecuteMsg::Close {
            proposal_id: second,
        },
        &[],
    )?;
    let third = parse_proposal_id(&repropose(&mut app, VOTER3, second)?)?;
    assert_eq!(proposal(&app, third)?.state.body_id, first);
    assert_eq!(proposal(&app, third)?.state.restarts, Some(second));
    assert_eq!(body(&app, first)?, body(&app, third)?);
    Ok(())
}

#[test]
fn proposal_description_limit_counts_utf8_bytes() -> TestResult {
    let mut app = mock_app(&[]);
    let (flex, _) =
        setup_test_case_fixed(&mut app, 4, Duration::Time(3600), vec![], false)?;
    let propose = |app: &mut App, size| {
        app.execute_contract(
            Addr::unchecked(VOTER1),
            flex.clone(),
            &ExecuteMsg::Propose {
                title: "Description size".into(),
                description: "é".repeat(size),
                msgs: vec![],
                latest: None,
            },
            &[],
        )
    };
    let err = propose(&mut app, 2049).unwrap_err();
    assert_eq!(
        err.downcast::<ContractError>()?,
        ContractError::DescriptionTooLong {}
    );
    assert_eq!(parse_proposal_id(&propose(&mut app, 2048)?)?, 1);
    Ok(())
}
