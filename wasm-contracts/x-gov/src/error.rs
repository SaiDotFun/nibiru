use nibiru_std::cw::StdError;
use thiserror::Error;

#[derive(Debug, Error, PartialEq)]
pub enum ContractError {
    #[error("{0}")]
    Std(#[from] StdError),

    #[error("voters must be distinct")]
    DuplicateVoter,

    #[error("sender is not a voter")]
    Unauthorized,

    #[error("deadline must be in the future")]
    InvalidDeadline,

    #[error("voting has closed")]
    VotingClosed,

    #[error("voting is still open")]
    VotingOpen,

    #[error("voter has already voted")]
    DuplicateVote,

    #[error("batch must contain between 1 and 8 messages")]
    InvalidBatchSize,

    #[error("only MsgSoftwareUpgrade is supported")]
    UnsupportedMessage,

    #[error("message exceeds 16 KiB")]
    MessageTooLarge,

    #[error("batch exceeds 80 KiB of decoded messages")]
    BatchTooLarge,

    #[error("proposal ID limit reached")]
    ProposalIdOverflow,

    #[error("proposal is finalized or executing")]
    ProposalClosed,

    #[error("a dispatch is already pending")]
    DispatchPending,

    #[error("unsupported reply ID {0}")]
    UnsupportedReply(u64),

    #[error("pending proposal is not executing")]
    ProposalNotExecuting,
}
