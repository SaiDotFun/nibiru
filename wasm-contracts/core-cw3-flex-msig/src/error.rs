use cw3::DepositError;
use nibiru_std::cw::StdError;
use nibiru_std::cw_utils::{PaymentError, ThresholdError};

use thiserror::Error;

#[derive(Error, Debug, PartialEq)]
pub enum ContractError {
    #[error("{0}")]
    Std(#[from] StdError),

    #[error("{0}")]
    Threshold(#[from] ThresholdError),

    #[error("A no threshold is required for this yes threshold")]
    MissingRejectThreshold {},

    #[error("Unsupported migration from version {version}")]
    UnsupportedMigration { version: String },

    #[error("Proposal description exceeds 4096 bytes")]
    DescriptionTooLong {},

    #[error("Migration limit must be positive")]
    ZeroMigrationLimit {},

    #[error("Only a proposal rejected by expiry can be restarted")]
    CannotRepropose {},

    #[error("Proposal already restarted as {proposal_id}")]
    AlreadyReproposed { proposal_id: u64 },

    #[error("At least one voting member must remain")]
    NoVotingMembers {},

    #[error("Voting period must be at least 3600 seconds or 1800 blocks and fit in an expiration")]
    InvalidVotingPeriod {},

    #[error("Fixed executor must be a group member")]
    ExecutorNotMember {},

    #[error("Group contract invalid address '{addr}'")]
    InvalidGroup { addr: String },

    #[error("Unauthorized")]
    Unauthorized {},

    #[error("Proposal is not open")]
    NotOpen {},

    #[error("Proposal voting period has expired")]
    Expired {},

    #[error("Proposal must expire before you can close it")]
    NotExpired {},

    #[error("Wrong expiration option")]
    WrongExpiration {},

    #[error("Already voted on this proposal")]
    AlreadyVoted {},

    #[error("Proposal must have passed and not yet been executed")]
    WrongExecuteStatus {},

    #[error("Cannot close completed or passed proposals")]
    WrongCloseStatus {},

    #[error("No pending refund for proposal {proposal_id}")]
    NoPendingRefund { proposal_id: u64 },

    #[error("{0}")]
    Payment(#[from] PaymentError),

    #[error("{0}")]
    Deposit(#[from] DepositError),
}
