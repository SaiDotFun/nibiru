use nibiru_std::cw_schema::{cw_serde, QueryResponses};
use nibiru_std::cw::{CosmosMsg, Empty};
use cw3::{UncheckedDepositInfo, Vote};
use cw4::MemberChangedHookMsg;
use nibiru_std::cw_utils::{Duration, Expiration, Threshold};
use serde::{Deserialize, Deserializer};

use crate::state::{Executor, ProposalState, ProposalStatus};

#[cw_serde]
pub struct InstantiateMsg {
    // this is the group contract that contains the member list
    pub group_addr: String,
    pub threshold: Threshold,
    /// Absolute no weight required to reject. Defaults to the yes weight for
    /// an absolute-count threshold. Required for other threshold kinds.
    pub reject_threshold: Option<u64>,
    pub max_voting_period: Duration,
    // who is able to execute passed proposals
    // None means that anyone can execute
    pub executor: Option<Executor>,
    /// The cost of creating a proposal (if any).
    pub proposal_deposit: Option<UncheckedDepositInfo>,
}

#[cw_serde]
pub struct MigrateMsg {
    /// Absolute no weight required to reject a proposal.
    pub reject_threshold: u64,
}

#[cw_serde]
#[derive(Default)]
pub struct ConfigUpdate {
    pub threshold: Option<u64>,
    pub reject_threshold: Option<u64>,
    pub max_voting_period: Option<Duration>,
    /// Omit to keep the executor. Use null to allow any sender.
    #[serde(
        default,
        deserialize_with = "deserialize_update",
        skip_serializing_if = "Option::is_none"
    )]
    pub executor: Option<Option<Executor>>,
    /// Omit to keep the deposit policy. Use null to remove the deposit.
    #[serde(
        default,
        deserialize_with = "deserialize_update",
        skip_serializing_if = "Option::is_none"
    )]
    pub proposal_deposit: Option<Option<UncheckedDepositInfo>>,
}

fn deserialize_update<'de, T, D>(
    deserializer: D,
) -> Result<Option<Option<T>>, D::Error>
where
    T: Deserialize<'de>,
    D: Deserializer<'de>,
{
    Option::deserialize(deserializer).map(Some)
}

// TODO: add some T variants? Maybe good enough as fixed Empty for now
#[cw_serde]
pub enum ExecuteMsg {
    Propose {
        title: String,
        description: String,
        msgs: Vec<CosmosMsg<Empty>>,
        // note: we ignore API-spec'd earliest if passed, always opens immediately
        latest: Option<Expiration>,
    },
    Vote {
        proposal_id: u64,
        vote: Vote,
    },
    Execute {
        proposal_id: u64,
    },
    Close {
        proposal_id: u64,
    },
    /// Pay a pending rejection refund to the original proposer.
    ClaimRefund {
        proposal_id: u64,
    },
    /// Convert up to `limit` proposal IDs, starting at the migration cursor.
    MigrateProposals {
        limit: u32,
    },
    /// Changes config through a passed self-call.
    UpdateConfig(ConfigUpdate),
    /// Start a new vote on the same messages after expiry.
    Repropose {
        proposal_id: u64,
    },
    /// Handles update hook messages from the group contract
    MemberChangedHook(MemberChangedHookMsg),
}

// We can also add this as a cw3 extension
#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(nibiru_std::cw_utils::ThresholdResponse)]
    Threshold {},
    #[returns(u64)]
    RejectThreshold {},
    #[returns(ProposalResponse)]
    Proposal { proposal_id: u64 },
    #[returns(crate::state::ProposalBody)]
    ProposalBody { proposal_id: u64 },
    #[returns(ProposalListResponse)]
    ListProposals {
        start_after: Option<u64>,
        limit: Option<u32>,
    },
    #[returns(ProposalListResponse)]
    ReverseProposals {
        start_before: Option<u64>,
        limit: Option<u32>,
    },
    #[returns(cw3::VoteResponse)]
    Vote { proposal_id: u64, voter: String },
    #[returns(cw3::VoteListResponse)]
    ListVotes {
        proposal_id: u64,
        start_after: Option<String>,
        limit: Option<u32>,
    },
    #[returns(cw3::VoterResponse)]
    Voter { address: String },
    #[returns(cw3::VoterListResponse)]
    ListVoters {
        start_after: Option<String>,
        limit: Option<u32>,
    },
    /// Gets the current configuration.
    #[returns(crate::state::Config)]
    Config {},
}

#[cw_serde]
pub struct ProposalResponse {
    pub id: u64,
    pub status: ProposalStatus,
    pub state: ProposalState,
}

#[cw_serde]
pub struct ProposalListResponse {
    pub proposals: Vec<ProposalResponse>,
    pub proposal_count: u64,
}
