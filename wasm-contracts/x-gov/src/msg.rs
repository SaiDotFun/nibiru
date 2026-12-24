use nibiru_std::cw::{Binary, CustomMsg};
use nibiru_std::cw_schema::{cw_serde, QueryResponses};

#[cw_serde]
pub struct InstantiateMsg {
    pub voters: [String; 3],
}

#[cw_serde]
pub struct UpgradeMsg {
    pub type_url: String,
    pub value: Binary,
}

#[cw_serde]
pub enum ExecuteMsg {
    Propose {
        deadline: u64,
        msgs: Vec<UpgradeMsg>,
    },
    Vote {
        proposal_id: u64,
        yes: bool,
    },
}

#[cw_serde]
pub enum SudoMsg {
    Finalize { proposal_id: u64 },
}

#[cw_serde]
#[derive(QueryResponses)]
pub enum QueryMsg {
    #[returns(ProposalResponse)]
    Proposal { proposal_id: u64 },
}

#[cw_serde]
pub enum ProposalStatus {
    Open,
    Executing,
    Executed,
    Failed,
    Rejected,
}

#[cw_serde]
pub struct ProposalResponse {
    pub proposal_id: u64,
    pub yes_count: u8,
    pub no_count: u8,
    pub status: ProposalStatus,
}

#[cw_serde]
pub enum GovMsg {
    GovExecute { proposal_id: u64 },
}

impl CustomMsg for GovMsg {}
