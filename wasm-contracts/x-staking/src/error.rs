use nibiru_std::cw::StdError;
use thiserror::Error;

pub type ContractResult<T> = Result<T, ContractError>;

/// Texts start with the Go module's codespace and code, so the host can return
/// the same transaction error as before.
#[derive(Debug, Error, PartialEq)]
pub enum ContractError {
    #[error("{0}")]
    Std(#[from] StdError),
    #[error("sdk/18: {0}: invalid request")]
    InvalidRequest(String),
    #[error("sdk/38: {0}: not found")]
    NotFound(String),
    #[error("{0}")]
    InvalidParams(String),
    #[error("staking/3: validator does not exist")]
    NoValidatorFound,
    #[error("staking/4: validator already exist for this operator address; must use new validator operator address")]
    ValidatorOwnerExists,
    #[error("staking/5: validator already exist for this pubkey; must use new validator pubkey")]
    ValidatorPubKeyExists,
    #[error("staking/7: validator for this address is currently jailed")]
    ValidatorJailed,
    #[error("staking/9: commission must be positive")]
    CommissionNegative,
    #[error("staking/10: commission cannot be more than 100%")]
    CommissionHuge,
    #[error("staking/11: commission cannot be more than the max rate")]
    CommissionGtMaxRate,
    #[error("staking/12: commission cannot be changed more than once in 24h")]
    CommissionUpdateTime,
    #[error("staking/13: commission change rate must be positive")]
    CommissionChangeRateNegative,
    #[error("staking/14: commission change rate cannot be more than the max rate")]
    CommissionChangeRateGtMaxRate,
    #[error("staking/15: commission cannot be changed more than max change rate")]
    CommissionGtMaxChangeRate,
    #[error("staking/16: validator's self delegation must be greater than their minimum self delegation")]
    SelfDelegationBelowMinimum,
    #[error("staking/17: minimum self delegation cannot be decrease")]
    MinSelfDelegationDecreased,
    #[error("staking/19: no delegation for (address, validator) tuple")]
    NoDelegation,
    #[error("staking/21: delegator does not contain delegation")]
    NoDelegatorForAddress,
    #[error("staking/22: insufficient delegation shares")]
    InsufficientShares,
    #[error("staking/24: {0}: not enough delegation shares")]
    NotEnoughDelegationShares(String),
    #[error("staking/26: no unbonding delegation found")]
    NoUnbondingDelegation,
    #[error("staking/27: too many unbonding delegation entries for (delegator, validator) tuple")]
    MaxUnbondingDelegationEntries,
    #[error("staking/28: no redelegation found")]
    NoRedelegation,
    #[error("staking/29: cannot redelegate to the same validator")]
    SelfRedelegation,
    #[error("staking/30: too few tokens to redelegate (truncates to zero tokens)")]
    TinyRedelegationAmount,
    #[error("staking/31: redelegation destination validator not found")]
    BadRedelegationDst,
    #[error("staking/32: redelegation to this validator already in progress; first redelegation to this validator must complete before next redelegation")]
    TransitiveRedelegation,
    #[error("staking/33: too many redelegation entries for (delegator, src-validator, dst-validator) tuple")]
    MaxRedelegationEntries,
    #[error("staking/34: cannot delegate to validators with invalid (zero) ex-rate")]
    DelegatorShareExRateInvalid,
    #[error("staking/40: commission cannot be less than min rate")]
    CommissionLtMinRate,
}
