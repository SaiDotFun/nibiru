use nibiru_std::cw::StdError;
use thiserror::Error;

/// Messages match the x/gov sentinel errors so that adapters can map them.
#[derive(Debug, Error, PartialEq)]
pub enum ContractError {
    #[error("{0}")]
    Std(#[from] StdError),

    #[error("{0}: unknown proposal")]
    UnknownProposal(u64),

    #[error("{0}: inactive proposal")]
    InactiveProposal(u64),

    #[error("{0}: invalid vote option")]
    InvalidVote(String),

    #[error("no messages proposed: either metadata or messages are required")]
    NoProposalMsgs,

    #[error("expected gov account as only signer: got {0}")]
    InvalidSigner(String),

    #[error("got metadata with length {0}: metadata too long")]
    MetadataTooLong(usize),

    #[error("was ({got}), need ({need}): minimum deposit is too small")]
    MinDepositTooSmall { got: String, need: String },

    #[error("proposal {0} cannot be empty")]
    EmptyField(&'static str),

    #[error("invalid gov deposit denom {0:?}: not a minimum deposit denom")]
    InvalidDepositDenom(String),

    #[error("{0}: invalid coins")]
    InvalidCoins(String),

    #[error("only the chain may end a block")]
    NotAdapter,

    #[error("invalid parameters: {0}")]
    InvalidParams(String),

    #[error("this message does not accept funds")]
    UnexpectedFunds,

    #[error("unknown reply ID {0}")]
    UnknownReply(u64),
}
