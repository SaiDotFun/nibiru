use nibiru_std::cw::{OverflowError, StdError, Uint256};
use thiserror::Error;

pub type Result<T> = std::result::Result<T, ContractError>;

/// Any error fails the whole message, and the host drops its writes.
#[derive(Error, Debug, PartialEq)]
pub enum ContractError {
    #[error("{0}")]
    Std(#[from] StdError),
    #[error("{0}")]
    Overflow(#[from] OverflowError),
    #[error("invalid address: {0}")]
    InvalidAddress(String),
    #[error("invalid denom: {0}")]
    InvalidDenom(String),
    #[error("invalid coins: {0}")]
    InvalidCoins(String),
    #[error("insufficient funds: spendable {spendable}{denom} is smaller than {needed}{denom}")]
    InsufficientFunds {
        denom: String,
        spendable: Uint256,
        needed: Uint256,
    },
    #[error("locked amount exceeds account balance: {locked}{denom} > {balance}{denom}")]
    LockedExceedsBalance {
        denom: String,
        locked: Uint256,
        balance: Uint256,
    },
    #[error("insufficient funds: balance {balance} wei is smaller than {needed} wei")]
    InsufficientWei { balance: Uint256, needed: Uint256 },
    #[error("{0} transfers are currently disabled")]
    SendDisabled(String),
    #[error("{0} is not allowed to receive funds")]
    Blocked(String),
    #[error("unauthorized: {0}")]
    Unauthorized(String),
    #[error("invalid genesis: {0}")]
    InvalidGenesis(String),
    #[error("corrupt bank record: {0}")]
    Corrupt(&'static str),
}
