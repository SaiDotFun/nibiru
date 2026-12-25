use std::collections::BTreeMap;

use nibiru_std::cw::{
    coin, coins, from_json,
    testing::{
        mock_dependencies, mock_env, mock_info, MockApi, MockQuerier,
        MockStorage,
    },
    Coin, CosmosMsg, DepsMut, Env, Order, OwnedDeps, Reply, Response, StdError,
    SubMsgResponse, SubMsgResult, Uint256,
};

use crate::{
    contract::{
        end_block, execute, instantiate, query, reply, DEPOSITS_PER_STEP,
        EXECUTION_GAS_LIMIT, MAX_SCAN,
    },
    error::ContractError,
    msg::*,
    state::{
        first_due, load_messages, ACTIVE_QUEUE, CLOSING, DEPOSITS,
        INACTIVE_QUEUE, MESSAGES, NEXT_PROPOSAL_ID, PARAMS, PROPOSALS, VOTES,
    },
    tally::TallyOutcome,
};

const GOV: &str = "gov";
const HOUR: u64 = 3_600;

/// Runs the contract and applies its messages to a small ledger.
struct Chain {
    deps: OwnedDeps<MockStorage, MockApi, MockQuerier>,
    env: Env,
    gov_balance: u128,
    refunds: BTreeMap<String, u128>,
    burned: u128,
    executed: Vec<u64>,
    execution_fails: bool,
    tally: TallyOutcome,
}

fn params() -> Params {
    Params {
        min_deposit: coins(100, "unibi"),
        max_deposit_period_nanos: (HOUR * 1_000_000_000).into(),
        voting_period_nanos: (2 * HOUR * 1_000_000_000).into(),
        quorum: "0.334000000000000000".into(),
        threshold: "0.5".into(),
        veto_threshold: "0.334".into(),
        min_initial_deposit_ratio: "0.0".into(),
        burn_vote_quorum: false,
        burn_proposal_deposit_prevote: false,
        burn_vote_veto: true,
    }
}

fn msg(type_url: &str, len: usize) -> AnyMsg {
    AnyMsg {
        type_url: type_url.into(),
        value: vec![7; len].into(),
    }
}

fn options(votes: &[(VoteOption, &str)]) -> Vec<WeightedVoteOption> {
    votes
        .iter()
        .map(|(option, weight)| WeightedVoteOption {
            option: *option,
            weight: (*weight).into(),
        })
        .collect()
}

fn total(coins: &[Coin]) -> u128 {
    coins.iter().map(|coin| coin.amount.u128()).sum()
}

type Event = (String, Vec<(String, String)>);

fn attribute<'a>(events: &'a [Event], kind: &str, key: &str) -> Vec<&'a str> {
    events
        .iter()
        .filter(|event| event.0 == kind)
        .flat_map(|event| &event.1)
        .filter(|attr| attr.0 == key)
        .map(|attr| attr.1.as_str())
        .collect()
}

impl Chain {
    fn new(params: Params) -> Self {
        let mut deps = mock_dependencies();
        instantiate(
            deps.as_mut(),
            mock_env(),
            mock_info("creator", &[]),
            InstantiateMsg {
                adapter: "adapter".into(),
                gov_account: GOV.into(),
                staking: "staking".into(),
            },
        )
        .unwrap();
        PARAMS.save(&mut deps.storage, &params).unwrap();
        NEXT_PROPOSAL_ID.save(&mut deps.storage, &7).unwrap();
        Self {
            deps,
            env: mock_env(),
            gov_balance: 0,
            refunds: BTreeMap::new(),
            burned: 0,
            executed: vec![],
            execution_fails: false,
            tally: TallyOutcome {
                passes: true,
                burn_deposits: false,
                result: TallyResult {
                    yes: 5u8.into(),
                    ..Default::default()
                },
            },
        }
    }

    fn apply(
        &mut self,
        sender: &str,
        response: Response<HostMsg>,
    ) -> Vec<Event> {
        let mut events = vec![];
        for sub in response.messages {
            match sub.msg {
                CosmosMsg::Custom(HostMsg::EmitEvent { kind, attributes }) => {
                    events.push((kind, attributes));
                }
                CosmosMsg::Custom(HostMsg::SendFromCaller {
                    from,
                    to,
                    amount,
                }) => {
                    assert_eq!((from.as_str(), to.as_str()), (sender, GOV));
                    self.gov_balance += total(&amount);
                }
                CosmosMsg::Custom(HostMsg::CheckProposal { proposal_id }) => {
                    load_messages(&self.deps.storage, proposal_id).unwrap();
                }
                CosmosMsg::Custom(HostMsg::SendFromModule { to, amount }) => {
                    let amount = total(&amount);
                    self.gov_balance -= amount;
                    *self.refunds.entry(to).or_default() += amount;
                }
                CosmosMsg::Custom(HostMsg::BurnFromModule { amount }) => {
                    self.gov_balance -= total(&amount);
                    self.burned += total(&amount);
                }
                CosmosMsg::Custom(HostMsg::ExecuteProposal { proposal_id }) => {
                    assert_eq!(sub.gas_limit, Some(EXECUTION_GAS_LIMIT));
                    self.executed.push(proposal_id);
                    let result = if self.execution_fails {
                        SubMsgResult::Err("failed".into())
                    } else {
                        SubMsgResult::Ok(SubMsgResponse {
                            events: vec![],
                            data: None,
                        })
                    };
                    let response = reply(
                        self.deps.as_mut(),
                        self.env.clone(),
                        Reply { id: sub.id, result },
                    )
                    .unwrap();
                    events.extend(self.apply(sender, response));
                }
                other => panic!("unexpected message {other:?}"),
            }
        }
        events
    }

    fn execute(
        &mut self,
        sender: &str,
        msg: ExecuteMsg,
    ) -> Result<Vec<Event>, ContractError> {
        let response = execute(
            self.deps.as_mut(),
            self.env.clone(),
            mock_info(sender, &[]),
            msg,
        )?;
        Ok(self.apply(sender, response))
    }

    fn submit(&mut self, deposit: u128) -> Result<Vec<Event>, ContractError> {
        let funds = if deposit == 0 {
            vec![]
        } else {
            coins(deposit, "unibi")
        };
        self.execute(
            "proposer",
            ExecuteMsg::SubmitProposal {
                initial_deposit: funds,
                messages: vec![msg("/a.Msg", 3), msg("/b.Msg", 4)],
                metadata: "".into(),
                title: "title".into(),
                summary: "summary".into(),
            },
        )
    }

    fn deposit(
        &mut self,
        sender: &str,
        proposal_id: u64,
        amount: u128,
    ) -> Result<Vec<Event>, ContractError> {
        self.execute(
            sender,
            ExecuteMsg::Deposit {
                proposal_id,
                amount: coins(amount, "unibi"),
            },
        )
    }

    fn vote(
        &mut self,
        proposal_id: u64,
        votes: &[(VoteOption, &str)],
    ) -> Result<Vec<Event>, ContractError> {
        self.execute(
            "voter",
            ExecuteMsg::Vote {
                proposal_id,
                options: options(votes),
                metadata: "".into(),
            },
        )
    }

    fn step(&mut self) -> Vec<Event> {
        let outcome = self.tally.clone();
        let tally = |_: DepsMut, _: &Env, _| Ok(Some(outcome.clone()));
        let response =
            end_block(self.deps.as_mut(), self.env.clone(), tally).unwrap();
        self.apply("adapter", response)
    }

    fn anything_due(&self) -> bool {
        let (storage, now) = (&self.deps.storage, self.env.block.time.nanos());
        CLOSING.exists(storage)
            || first_due(storage, &INACTIVE_QUEUE, now).unwrap().is_some()
            || first_due(storage, &ACTIVE_QUEUE, now).unwrap().is_some()
    }

    /// Ends a block `seconds` later.
    fn end_block_after(&mut self, seconds: u64) -> Vec<Event> {
        self.env.block.time = self.env.block.time.plus_seconds(seconds);
        let mut events = vec![];
        while self.anything_due() {
            events.extend(self.step());
        }
        events
    }

    fn query<T: serde::de::DeserializeOwned>(&self, msg: QueryMsg) -> T {
        from_json(query(self.deps.as_ref(), self.env.clone(), msg).unwrap())
            .unwrap()
    }

    fn proposal(&self, id: u64) -> Proposal {
        PROPOSALS.load(&self.deps.storage, id).unwrap()
    }

    fn assert_nothing_pending(&self) {
        let storage = &self.deps.storage;
        assert!(!CLOSING.exists(storage));
        assert!(DEPOSITS.is_empty(storage));
        assert!(ACTIVE_QUEUE.is_empty(storage));
        assert!(INACTIVE_QUEUE.is_empty(storage));
        assert_eq!(self.gov_balance, 0);
    }
}

#[test]
fn proposal_passes_after_reaching_the_minimum_deposit() {
    let mut chain = Chain::new(params());
    let events = chain.submit(40).unwrap();
    assert_eq!(attribute(&events, "submit_proposal", "proposal_id"), ["7"]);
    assert_eq!(
        attribute(&events, "submit_proposal", "proposal_messages"),
        [",/a.Msg,/b.Msg"]
    );
    assert_eq!(
        attribute(&events, "proposal_deposit", "amount"),
        ["40unibi"]
    );
    assert_eq!(chain.proposal(7).status, ProposalStatus::DepositPeriod);
    assert_eq!(
        chain.vote(7, &[(VoteOption::Yes, "1")]),
        Err(ContractError::InactiveProposal(7))
    );

    let events = chain.deposit("friend", 7, 60).unwrap();
    assert_eq!(
        attribute(&events, "proposal_deposit", "voting_period_start"),
        ["7"]
    );
    let proposal = chain.proposal(7);
    assert_eq!(proposal.status, ProposalStatus::VotingPeriod);
    assert_eq!(proposal.total_deposit, coins(100, "unibi"));
    assert_eq!(proposal.voting_start_time, Some(chain.env.block.time));
    assert_eq!(chain.gov_balance, 100);

    // Deposits stay open during the voting period.
    chain.deposit("friend", 7, 1).unwrap();
    chain.vote(7, &[(VoteOption::Yes, "1")]).unwrap();
    assert!(chain.end_block_after(2 * HOUR - 1).is_empty());
    let events = chain.end_block_after(1);
    assert_eq!(
        attribute(&events, "active_proposal", "proposal_result"),
        ["proposal_passed"]
    );
    assert_eq!(chain.executed, [7]);
    assert_eq!(chain.refunds["proposer"], 40);
    assert_eq!(chain.refunds["friend"], 61);
    let proposal = chain.proposal(7);
    assert_eq!(proposal.status, ProposalStatus::Passed);
    assert_eq!(proposal.final_tally_result.yes, Uint256::from(5u8));
    assert_eq!(proposal.total_deposit, coins(101, "unibi"));
    chain.assert_nothing_pending();
    assert_eq!(
        chain.deposit("friend", 7, 1),
        Err(ContractError::InactiveProposal(7))
    );
}

#[test]
fn failed_execution_and_rejection_keep_the_proposal() {
    let mut chain = Chain::new(params());
    chain.submit(100).unwrap();
    chain.execution_fails = true;
    let events = chain.end_block_after(2 * HOUR);
    assert_eq!(
        attribute(&events, "active_proposal", "proposal_result"),
        ["proposal_failed"]
    );
    assert_eq!(chain.proposal(7).status, ProposalStatus::Failed);
    assert_eq!(chain.refunds["proposer"], 100);

    chain.submit(100).unwrap();
    chain.tally.passes = false;
    chain.tally.burn_deposits = true;
    let events = chain.end_block_after(2 * HOUR);
    assert_eq!(
        attribute(&events, "active_proposal", "proposal_result"),
        ["proposal_rejected"]
    );
    assert_eq!(chain.proposal(8).status, ProposalStatus::Rejected);
    assert_eq!(chain.burned, 100);
    assert_eq!(chain.executed, [7]);
    chain.assert_nothing_pending();
}

#[test]
fn proposal_without_enough_deposit_is_dropped() {
    for burn in [false, true] {
        let mut params = params();
        params.burn_proposal_deposit_prevote = burn;
        let mut chain = Chain::new(params);
        chain.submit(99).unwrap();
        // The deposit period includes the block at its end time.
        assert!(chain.end_block_after(HOUR - 1).is_empty());
        let events = chain.end_block_after(1);
        assert_eq!(
            attribute(&events, "inactive_proposal", "proposal_result"),
            ["proposal_dropped"]
        );
        assert!(!PROPOSALS.has(&chain.deps.storage, 7));
        assert!(MESSAGES
            .keys_raw(&chain.deps.storage, None, None, Order::Ascending)
            .next()
            .is_none());
        let refunded = chain.refunds.get("proposer").copied().unwrap_or(0);
        assert_eq!(
            (refunded, chain.burned),
            if burn { (0, 99) } else { (99, 0) }
        );
        chain.assert_nothing_pending();
    }
}

#[test]
fn deposits_are_settled_in_bounded_pages() {
    let mut chain = Chain::new(params());
    chain.submit(0).unwrap();
    let count = 2 * DEPOSITS_PER_STEP;
    for i in 0..count {
        chain.deposit(&format!("depositor{i:03}"), 7, 1).unwrap();
    }
    chain.env.block.time = chain.env.block.time.plus_seconds(2 * HOUR);

    chain.step(); // tally
                  // The proposal takes no votes or deposits while it is closing.
    assert_eq!(
        chain.deposit("late", 7, 1),
        Err(ContractError::InactiveProposal(7))
    );
    assert_eq!(
        chain.vote(7, &[(VoteOption::No, "1")]),
        Err(ContractError::InactiveProposal(7))
    );
    chain.step();
    assert_eq!(chain.refunds.len(), DEPOSITS_PER_STEP);
    assert!(chain.executed.is_empty());

    chain.end_block_after(0);
    // The proposer's empty deposit gets an empty payment, as in Go.
    assert_eq!(chain.refunds.remove("proposer"), Some(0));
    assert_eq!(chain.refunds.len(), count);
    assert_eq!(chain.executed, [7]);
    chain.assert_nothing_pending();
}

#[test]
fn expired_proposals_close_in_order_of_their_end_time() {
    let mut chain = Chain::new(params());
    chain.submit(10).unwrap();
    chain.submit(100).unwrap();
    chain.submit(100).unwrap();
    chain.env.block.time = chain.env.block.time.plus_seconds(1);
    chain.deposit("friend", 7, 90).unwrap();
    chain.submit(1).unwrap();
    let events = chain.end_block_after(2 * HOUR);
    assert_eq!(chain.executed, [8, 9, 7]);
    // The dropped proposal comes before every vote.
    assert_eq!(events[0].0, "inactive_proposal");
    chain.assert_nothing_pending();
}

#[test]
fn initial_deposit_ratio_rounds_half_to_even() {
    let mut params = params();
    params.min_initial_deposit_ratio = "0.025".into(); // 2.5 rounds to 2
    let mut chain = Chain::new(params.clone());
    assert!(matches!(
        chain.submit(1),
        Err(ContractError::MinDepositTooSmall { .. })
    ));
    chain.submit(2).unwrap();

    params.min_initial_deposit_ratio = "0.035".into(); // 3.5 rounds to 4
    assert!(params.check_initial_deposit(&coins(3, "unibi")).is_err());
    assert!(params.check_initial_deposit(&coins(4, "unibi")).is_ok());

    // The SDK rejects an empty deposit even when the share rounds to zero.
    params.min_initial_deposit_ratio = "0.001".into();
    assert!(params.check_initial_deposit(&[]).is_err());
    assert!(params.check_initial_deposit(&coins(1, "unibi")).is_ok());
}

#[test]
fn deposits_accept_only_minimum_deposit_denoms() {
    let mut chain = Chain::new(params());
    chain.submit(0).unwrap();
    assert_eq!(
        chain.execute(
            "friend",
            ExecuteMsg::Deposit {
                proposal_id: 7,
                amount: vec![coin(5, "unibi"), coin(5, "zzz")],
            },
        ),
        Err(ContractError::InvalidDepositDenom("zzz".into()))
    );
    assert_eq!(
        chain.deposit("friend", 7, 0),
        Err(ContractError::InvalidCoins("0unibi".into()))
    );
    assert_eq!(
        chain.deposit("friend", 99, 1),
        Err(ContractError::UnknownProposal(99))
    );
}

#[test]
fn votes_are_validated_and_replaced() {
    use VoteOption::*;
    let mut chain = Chain::new(params());
    chain.submit(100).unwrap();
    for bad in [
        &[][..],
        &[(Yes, "0")],
        &[(Yes, "-1")],
        &[(Yes, "x")],
        &[(Yes, "0.9")],
        &[(Yes, "1.1")],
        &[(Yes, "1"), (No, "0.1")],
        &[(Yes, "0.5"), (Yes, "0.5")],
    ] {
        assert!(
            matches!(chain.vote(7, bad), Err(ContractError::InvalidVote(_))),
            "{bad:?}"
        );
    }
    chain.vote(7, &[(Yes, "1")]).unwrap();
    chain.vote(7, &[(Yes, "+.5"), (No, "+0.5")]).unwrap();
    let split = [(NoWithVeto, "0.30"), (Abstain, "0.7")];
    let events = chain.vote(7, &split).unwrap();
    assert_eq!(
        attribute(&events, "proposal_vote", "option"),
        ["option:VOTE_OPTION_NO_WITH_VETO weight:\"0.30\" \n\
          option:VOTE_OPTION_ABSTAIN weight:\"0.7\""]
    );
    let votes: Vec<VoteResponse> = chain.query(QueryMsg::Votes {
        proposal_id: 7,
        start_after: None,
        limit: None,
    });
    assert_eq!(votes.len(), 1);
    assert_eq!(votes[0].options, options(&split));
    assert!(VOTES.prefix(8).is_empty(&chain.deps.storage));
}

#[test]
fn submission_checks_text_and_messages() {
    let submit = |messages, metadata: &str, title: &str, summary: &str| {
        Chain::new(params()).execute(
            "proposer",
            ExecuteMsg::SubmitProposal {
                initial_deposit: vec![],
                messages,
                metadata: metadata.into(),
                title: title.into(),
                summary: summary.into(),
            },
        )
    };
    let long = "x".repeat(256);
    let max = "x".repeat(255);
    assert_eq!(
        submit(vec![], "", "t", "s"),
        Err(ContractError::NoProposalMsgs)
    );
    assert_eq!(
        submit(vec![], "m", "", "s"),
        Err(ContractError::EmptyField("title"))
    );
    assert_eq!(
        submit(vec![], "m", "t", ""),
        Err(ContractError::EmptyField("summary"))
    );
    for (m, t, s) in [
        (&long, &max, &max),
        (&max, &long, &max),
        (&max, &max, &long),
    ] {
        assert_eq!(
            submit(vec![], m, t, s),
            Err(ContractError::MetadataTooLong(256))
        );
    }
    let events = submit(vec![], &max, &max, &max).unwrap();
    assert_eq!(
        attribute(&events, "submit_proposal", "proposal_messages"),
        [""]
    );
}

#[test]
fn large_messages_round_trip_through_chunks() {
    let mut chain = Chain::new(params());
    let messages = vec![msg("/store.Code", 900_000), msg("/b", 0)];
    chain
        .execute(
            "proposer",
            ExecuteMsg::SubmitProposal {
                initial_deposit: vec![],
                messages: messages.clone(),
                metadata: "".into(),
                title: "t".into(),
                summary: "s".into(),
            },
        )
        .unwrap();
    let response: ProposalResponse =
        chain.query(QueryMsg::Proposal { proposal_id: 7 });
    assert_eq!(response.messages, messages);
}

#[test]
fn only_the_gov_account_updates_valid_params() {
    let mut chain = Chain::new(params());
    let mut next = params();
    next.quorum = "0.1".into();
    let update = |params: &Params| ExecuteMsg::UpdateParams {
        params: params.clone(),
    };
    assert_eq!(
        chain.execute("proposer", update(&next)),
        Err(ContractError::InvalidSigner("proposer".into()))
    );
    chain.execute(GOV, update(&next)).unwrap();
    assert_eq!(chain.query::<Params>(QueryMsg::Params {}), next);

    let edits: [fn(&mut Params); 13] = [
        |p| p.min_deposit = vec![],
        |p| p.min_deposit = vec![coin(0, "unibi")],
        |p| p.min_deposit = vec![coin(1, "unibi"), coin(1, "aaa")],
        |p| p.min_deposit = vec![coin(1, "unibi"), coin(1, "unibi")],
        |p| p.min_deposit = vec![coin(1, "1x")],
        |p| p.max_deposit_period_nanos = 0u64.into(),
        |p| p.voting_period_nanos = u64::MAX.into(),
        |p| p.quorum = "1.1".into(),
        |p| p.quorum = "-0.1".into(),
        |p| p.threshold = "0".into(),
        |p| p.veto_threshold = "0".into(),
        |p| p.veto_threshold = "".into(),
        |p| p.min_initial_deposit_ratio = "2".into(),
    ];
    for (index, edit) in edits.iter().enumerate() {
        let mut bad = params();
        edit(&mut bad);
        assert!(
            matches!(
                chain.execute(GOV, update(&bad)),
                Err(ContractError::InvalidParams(_))
            ),
            "edit {index}"
        );
    }
}

#[test]
fn proposal_pages_filter_and_continue() {
    let mut chain = Chain::new(params());
    let total = MAX_SCAN as u64 + 10;
    for i in 0..total {
        chain.submit(if i + 1 == total { 100 } else { 0 }).unwrap();
    }
    let last = 6 + total;
    let page = |chain: &Chain, status, start_after, limit, reverse| {
        let page: ProposalsResponse = chain.query(QueryMsg::Proposals {
            status,
            voter: None,
            depositor: None,
            start_after,
            limit: Some(limit),
            reverse: Some(reverse),
        });
        let ids: Vec<u64> =
            page.proposals.iter().map(|p| p.proposal.id).collect();
        (ids, page.next)
    };
    assert_eq!(page(&chain, None, None, 2, false), (vec![7, 8], Some(8)));
    assert_eq!(page(&chain, None, Some(8), 1, false), (vec![9], Some(9)));
    assert_eq!(
        page(&chain, None, None, 2, true),
        (vec![last, last - 1], Some(last - 1))
    );
    // A rare match can lie beyond the first scan.
    let voting = Some(ProposalStatus::VotingPeriod);
    let (ids, next) = page(&chain, voting, None, 5, false);
    assert_eq!(ids, Vec::<u64>::new());
    assert_eq!(page(&chain, voting, next, 5, false), (vec![last], None));
}

#[test]
fn tally_errors_leave_the_proposal_queued() {
    let mut chain = Chain::new(params());
    chain.submit(100).unwrap();
    chain.env.block.time = chain.env.block.time.plus_seconds(2 * HOUR);
    let err = end_block(chain.deps.as_mut(), chain.env.clone(), |_, _, _| {
        Err(StdError::generic_err("staking").into())
    });
    assert!(err.is_err());
    assert!(!ACTIVE_QUEUE.is_empty(&chain.deps.storage));
}

#[test]
fn only_the_adapter_ends_blocks() {
    let mut chain = Chain::new(params());
    for sender in ["proposer", GOV] {
        assert_eq!(
            chain.execute(sender, ExecuteMsg::FailClosing {}),
            Err(ContractError::NotAdapter)
        );
        assert_eq!(
            chain.execute(sender, ExecuteMsg::EndBlock {}),
            Err(ContractError::NotAdapter)
        );
    }
    assert!(chain.execute("adapter", ExecuteMsg::EndBlock {}).is_ok());
}

#[test]
fn failed_close_leaves_the_next_proposal_due() {
    for (amount, kind) in [(40, "inactive_proposal"), (100, "active_proposal")] {
        let mut chain = Chain::new(params());
        chain.submit(amount).unwrap();
        chain.submit(100).unwrap();
        chain.env.block.time = chain.env.block.time.plus_seconds(2 * HOUR);
        // A first-step rollback leaves no closing cursor.
        let events = chain
            .execute("adapter", ExecuteMsg::FailClosing {})
            .unwrap();
        assert_eq!(
            attribute(&events, kind, "proposal_result"),
            ["proposal_failed"]
        );
        assert_eq!(attribute(&events, kind, "proposal_id"), ["7"]);
        chain.end_block_after(0);
        assert_eq!(chain.proposal(7).status, ProposalStatus::Failed);
        assert_eq!(chain.proposal(8).status, ProposalStatus::Passed);
        assert_eq!(chain.executed, [8]);
        assert_eq!(chain.gov_balance, amount);
        assert_eq!(chain.refunds["proposer"], 100);
        assert!(!chain.anything_due());
    }
}

#[test]
fn failed_deposit_step_clears_the_saved_cursor() {
    let mut chain = Chain::new(params());
    chain.submit(100).unwrap();
    chain.submit(100).unwrap();
    chain.env.block.time = chain.env.block.time.plus_seconds(2 * HOUR);
    chain.step();
    assert!(CLOSING.exists(&chain.deps.storage));
    chain
        .execute("adapter", ExecuteMsg::FailClosing {})
        .unwrap();
    assert!(!CLOSING.exists(&chain.deps.storage));
    chain.end_block_after(0);
    assert_eq!(chain.executed, [8]);
    assert_eq!(chain.gov_balance, 100);
}
