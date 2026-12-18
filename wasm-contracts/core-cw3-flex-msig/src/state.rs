use nibiru_std::cw_schema::cw_serde;
use nibiru_std::cw::{Addr, BlockInfo, CosmosMsg, QuerierWrapper, Timestamp};
use cw3::{DepositInfo, Proposal, Vote, Votes};
use cw4::Cw4Contract;
use nibiru_std::cw_state::{Item, Map};
use nibiru_std::cw_utils::{Duration, Expiration, Threshold};

use crate::error::ContractError;

/// Defines who is able to execute proposals once passed
#[cw_serde]
pub enum Executor {
    /// Any member of the voting group, even with 0 points
    Member,
    /// Only the given address
    Only(Addr),
}

#[cw_serde]
pub struct Config {
    pub threshold: Threshold,
    #[serde(default)]
    pub reject_threshold: u64,
    pub max_voting_period: Duration,
    // Total weight and voters are queried from this contract
    pub group_addr: Cw4Contract,
    // who is able to execute passed proposals
    // None means that anyone can execute
    pub executor: Option<Executor>,
    /// The price, if any, of creating a new proposal.
    pub proposal_deposit: Option<DepositInfo>,
}

impl Config {
    pub(crate) fn validate(
        &self,
        querier: &QuerierWrapper,
        block: &BlockInfo,
    ) -> Result<(), ContractError> {
        let total_weight = self.group_addr.total_weight(querier)?;
        if total_weight == 0 {
            return Err(ContractError::NoVotingMembers {});
        }
        self.threshold.validate(total_weight)?;
        Threshold::AbsoluteCount {
            weight: self.reject_threshold,
        }
        .validate(total_weight)?;
        let valid_period = match self.max_voting_period {
            Duration::Time(seconds) => {
                seconds >= 3600
                    && seconds <= (u64::MAX - block.time.nanos()) / 1_000_000_000
            }
            Duration::Height(blocks) => {
                blocks >= 1800 && block.height.checked_add(blocks).is_some()
            }
        };
        if !valid_period {
            return Err(ContractError::InvalidVotingPeriod {});
        }
        if let Some(Executor::Only(addr)) = &self.executor {
            if self.group_addr.is_member(querier, addr, None)?.is_none() {
                return Err(ContractError::ExecutorNotMember {});
            }
        }
        Ok(())
    }

    // Executor can be set in 3 ways:
    // - Member: any member of the voting group is authorized
    // - Only: only passed address is authorized
    // - None: Everyone are authorized
    pub fn authorize(
        &self,
        querier: &QuerierWrapper,
        sender: &Addr,
    ) -> Result<(), ContractError> {
        if let Some(executor) = &self.executor {
            match executor {
                Executor::Member => {
                    self.group_addr
                        .is_member(querier, sender, None)?
                        .ok_or(ContractError::Unauthorized {})?;
                }
                Executor::Only(addr) => {
                    if addr != sender {
                        return Err(ContractError::Unauthorized {});
                    }
                }
            }
        }
        Ok(())
    }
}

// unique items
pub const CONFIG: Item<Config> = Item::new("config");
pub(crate) const LEGACY_REJECT_THRESHOLD: Item<u64> =
    Item::new("reject_threshold");
pub const OPEN_IDS: Item<Vec<u64>> = Item::new("open_ids");
pub(crate) const LEGACY_MIGRATED_AT: Item<BlockInfo> =
    Item::new("legacy_migrated_at");
pub const MIGRATION_CURSOR: Item<u64> = Item::new("migration_cursor");
pub const PROPOSAL_STATES: Map<u64, ProposalState> =
    Map::new("proposals_v2_state");
pub const PROPOSAL_BODIES: Map<u64, ProposalBody> =
    Map::new("proposals_v2_body");

#[cw_serde]
pub struct Created {
    pub height: u64,
    /// Legacy proposals recorded the block height only.
    pub time: Option<Timestamp>,
}

#[cw_serde]
pub struct ProposalBallot {
    pub voter: Addr,
    pub vote: Vote,
    pub weight: u64,
}

#[cw_serde]
pub enum FinalOutcome {
    Executed,
    Rejected,
}

#[cw_serde]
#[derive(Copy)]
pub enum ProposalStatus {
    Open,
    Passed,
    Expired,
    Executed,
    Rejected,
}

#[cw_serde]
pub struct ProposalState {
    pub title: String,
    pub description: String,
    pub proposer: Addr,
    pub created: Created,
    pub expires: Expiration,
    pub votes: Votes,
    pub ballots: Vec<ProposalBallot>,
    pub message_count: u32,
    pub final_outcome: Option<FinalOutcome>,
    pub rejected_by_expiry: bool,
    pub body_id: u64,
    pub restarts: Option<u64>,
    pub restarted_as: Option<u64>,
    pub deposit: Option<DepositInfo>,
    /// Voting denominator for existing percentage and quorum configurations.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub relative_total_weight: Option<u64>,
}

impl ProposalState {
    pub(crate) fn status(
        &self,
        block: &BlockInfo,
        cfg: &Config,
    ) -> ProposalStatus {
        match self.final_outcome {
            Some(FinalOutcome::Executed) => ProposalStatus::Executed,
            Some(FinalOutcome::Rejected) => ProposalStatus::Rejected,
            None if self.is_passed(block, cfg) => ProposalStatus::Passed,
            None if self.votes.no >= cfg.reject_threshold => {
                ProposalStatus::Rejected
            }
            None if self.expires.is_expired(block) => ProposalStatus::Expired,
            None => ProposalStatus::Open,
        }
    }

    fn is_passed(&self, block: &BlockInfo, cfg: &Config) -> bool {
        if let Threshold::AbsoluteCount { weight } = cfg.threshold {
            return self.votes.yes >= weight;
        }
        // Retain the denominator for existing relative thresholds.
        let total_weight = self
            .relative_total_weight
            .unwrap_or_default()
            .max(self.votes.abstain);
        Proposal {
            title: String::new(),
            description: String::new(),
            start_height: self.created.height,
            expires: self.expires,
            msgs: vec![],
            status: cw3::Status::Open,
            votes: self.votes.clone(),
            threshold: cfg.threshold.clone(),
            total_weight,
            proposer: self.proposer.clone(),
            deposit: None,
        }
        .is_passed(block)
    }
}

#[cw_serde]
pub struct ProposalBody {
    pub msgs: Vec<CosmosMsg>,
}

/// Rejected proposals whose deposit is available to claim.
pub(crate) const PENDING_REFUNDS: Map<u64, ()> = Map::new("pending_refunds");
