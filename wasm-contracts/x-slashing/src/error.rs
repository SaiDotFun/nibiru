use nibiru_std::cw::StdError;
use thiserror::Error;

#[derive(Error, Debug, PartialEq)]
pub enum ContractError {
    #[error(transparent)]
    Std(#[from] StdError),

    #[error("unauthorized: {0}")]
    Unauthorized(String),

    #[error("this contract does not accept funds")]
    Funds,

    #[error("invalid slashing params: {0}")]
    InvalidParams(&'static str),

    #[error("invalid signing record for {address}: {reason}")]
    InvalidRecord {
        address: String,
        reason: &'static str,
    },

    #[error("invalid address: {0}")]
    InvalidAddress(String),

    #[error("expected signing info for validator {0} but not found")]
    MissingSigningInfo(String),

    #[error("invalid x/staking reply: {0}")]
    StakingReply(String),

    // The messages below match the x/slashing sentinel errors.
    #[error("address is not associated with any known validator")]
    NoValidatorForAddress,

    #[error("validator still jailed; cannot be unjailed")]
    ValidatorJailed,

    #[error("validator not jailed; cannot be unjailed")]
    ValidatorNotJailed,

    #[error("validator has no self-delegation; cannot be unjailed")]
    MissingSelfDelegation,

    #[error("{tokens} less than {minimum}: validator's self delegation less than minimum; cannot be unjailed")]
    SelfDelegationTooLow { tokens: String, minimum: String },

    #[error("no validator signing info found")]
    NoSigningInfoFound,
}
