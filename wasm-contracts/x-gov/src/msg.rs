use nibiru_std::cw::{
    Binary, Coin, CosmosMsg, CustomMsg, Timestamp, Uint128, Uint256, Uint64,
};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

use crate::import::ImportMsg;

/// Activation writes parameters and proposals as storage records afterwards.
#[cw_serde]
pub struct InstantiateMsg {
    pub adapter: String,
    pub gov_account: String,
    pub staking: String,
}

/// Decimals are strings because they keep the SDK's 18 digits.
#[cw_serde]
pub struct Params {
    pub min_deposit: Vec<Coin>,
    pub max_deposit_period_nanos: Uint64,
    pub voting_period_nanos: Uint64,
    pub quorum: String,
    pub threshold: String,
    pub veto_threshold: String,
    pub min_initial_deposit_ratio: String,
    pub burn_vote_quorum: bool,
    pub burn_proposal_deposit_prevote: bool,
    pub burn_vote_veto: bool,
}

#[cw_serde]
pub enum ExecuteMsg {
    SubmitProposal {
        messages: Vec<AnyMsg>,
        initial_deposit: Vec<Coin>,
        metadata: String,
        title: String,
        summary: String,
    },
    Deposit {
        proposal_id: u64,
        amount: Vec<Coin>,
    },
    /// Replaces the sender's earlier vote. Weights must add up to one.
    Vote {
        proposal_id: u64,
        options: Vec<WeightedVoteOption>,
        metadata: String,
    },
    /// Only the gov account may send this, through a passed proposal.
    UpdateParams {
        params: Params,
    },
    /// Does one bounded step of closing expired proposals. Only the adapter
    /// may send it. At the end of every block it repeats this until `closing`
    /// is unset and neither queue starts with an expired proposal.
    EndBlock {},
}

#[cw_serde]
pub enum SudoMsg {
    Import(ImportMsg),
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(Params)]
    Params {},
    #[returns(ProposalResponse)]
    Proposal { proposal_id: u64 },
    /// Proposals after `start_after` in ID order, or before it when `reverse`
    /// is true. A page can hold fewer matches than `limit` before the end:
    /// continue from `next` until it is null.
    #[returns(ProposalsResponse)]
    Proposals {
        status: Option<ProposalStatus>,
        voter: Option<String>,
        depositor: Option<String>,
        start_after: Option<u64>,
        limit: Option<u32>,
        reverse: Option<bool>,
    },
    #[returns(VoteResponse)]
    Vote { proposal_id: u64, voter: String },
    #[returns(Vec<VoteResponse>)]
    Votes {
        proposal_id: u64,
        start_after: Option<String>,
        limit: Option<u32>,
    },
    #[returns(DepositResponse)]
    Deposit { proposal_id: u64, depositor: String },
    #[returns(Vec<DepositResponse>)]
    Deposits {
        proposal_id: u64,
        start_after: Option<String>,
        limit: Option<u32>,
    },
    /// The running tally during the voting period, the final one afterwards.
    #[returns(TallyResult)]
    TallyResult { proposal_id: u64 },
}

/// A protobuf `Any`.
#[cw_serde]
pub struct AnyMsg {
    pub type_url: String,
    pub value: Binary,
}

#[cw_serde]
#[derive(Copy)]
pub enum ProposalStatus {
    DepositPeriod,
    VotingPeriod,
    Passed,
    Rejected,
    Failed,
}

#[cw_serde]
pub struct Proposal {
    pub id: u64,
    pub status: ProposalStatus,
    pub final_tally_result: TallyResult,
    pub submit_time: Timestamp,
    pub deposit_end_time: Timestamp,
    pub total_deposit: Vec<Coin>,
    pub voting_start_time: Option<Timestamp>,
    pub voting_end_time: Option<Timestamp>,
    pub metadata: String,
    pub title: String,
    pub summary: String,
    /// Empty on proposals from before the SDK recorded it.
    pub proposer: String,
}

#[cw_serde]
#[derive(Default)]
pub struct TallyResult {
    pub yes: Uint256,
    pub abstain: Uint256,
    pub no: Uint256,
    pub no_with_veto: Uint256,
}

#[cw_serde]
#[derive(Copy)]
pub enum VoteOption {
    Yes,
    Abstain,
    No,
    NoWithVeto,
}

#[cw_serde]
pub struct WeightedVoteOption {
    pub option: VoteOption,
    /// A decimal in (0, 1], kept as the voter wrote it.
    pub weight: String,
}

#[cw_serde]
pub struct ProposalResponse {
    pub proposal: Proposal,
    pub messages: Vec<AnyMsg>,
}

#[cw_serde]
pub struct ProposalsResponse {
    pub proposals: Vec<ProposalResponse>,
    pub next: Option<u64>,
}

#[cw_serde]
pub struct VoteResponse {
    pub voter: String,
    pub options: Vec<WeightedVoteOption>,
    pub metadata: String,
}

#[cw_serde]
pub struct DepositResponse {
    pub depositor: String,
    pub amount: Vec<Coin>,
}

/// Operations the host grants to the registered instance.
#[cw_serde]
pub enum HostMsg {
    /// Fails unless every stored message of the proposal decodes, passes
    /// basic validation, has a handler and is signed by the gov account alone.
    CheckProposal { proposal_id: u64 },
    /// Runs the stored messages in order as the gov account, all or nothing.
    ExecuteProposal { proposal_id: u64 },
    /// Pays from the gov account.
    SendFromModule { to: String, amount: Vec<Coin> },
    /// Burns from the gov account.
    Burn {
        denom: String,
        amount: Uint128,
        from: String,
    },
    /// Moves the caller's coins.
    SendFromCaller {
        from: String,
        to: String,
        amount: Vec<Coin>,
    },
    /// Emits a native event, because the host drops Wasm events in callbacks.
    EmitEvent {
        kind: String,
        attributes: Vec<(String, String)>,
    },
}

impl CustomMsg for HostMsg {}

impl From<HostMsg> for CosmosMsg<HostMsg> {
    fn from(msg: HostMsg) -> Self {
        Self::Custom(msg)
    }
}
