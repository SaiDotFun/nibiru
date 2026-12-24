//! What goes into the state machine and what comes out.

use std::result::Result;
use std::sync::Arc;
use std::time::Duration;

use nibiru_bft_types::*;

use crate::VoteError;

/// Hex node ID.
pub type PeerId = String;

/// Numbers match Go's `RoundStepType`; peers exchange them.
#[derive(Clone, Copy, Debug, PartialEq, Eq, PartialOrd, Ord, Hash)]
#[repr(u8)]
pub enum Step {
    NewHeight = 1,
    NewRound = 2,
    Propose = 3,
    Prevote = 4,
    PrevoteWait = 5,
    Precommit = 6,
    PrecommitWait = 7,
    Commit = 8,
}

impl TryFrom<u32> for Step {
    type Error = u32;
    fn try_from(number: u32) -> Result<Self, u32> {
        use Step::*;
        let all = [
            NewHeight,
            NewRound,
            Propose,
            Prevote,
            PrevoteWait,
            Precommit,
            PrecommitWait,
            Commit,
        ];
        all.into_iter()
            .find(|step| *step as u32 == number)
            .ok_or(number)
    }
}

#[derive(Clone, Debug, PartialEq, Eq)]
pub struct Config {
    pub timeout_propose: Duration,
    pub timeout_propose_delta: Duration,
    pub timeout_prevote: Duration,
    pub timeout_prevote_delta: Duration,
    pub timeout_precommit: Duration,
    pub timeout_precommit_delta: Duration,
    pub timeout_commit: Duration,
    pub skip_timeout_commit: bool,
    pub create_empty_blocks: bool,
    pub create_empty_blocks_interval: Duration,
}

/// The part of the chain state that consensus reads, as of
/// `last_block_height`. The driver builds it from the full state.
#[derive(Clone, Debug, PartialEq, Eq)]
pub struct ChainState {
    pub chain_id: String,
    pub initial_height: i64,
    /// 0 before the first block.
    pub last_block_height: i64,
    pub validators: ValidatorSet,
    pub last_validators: ValidatorSet,
    pub app_hash: Hash,
    /// `app_hash` in the header of the last block, if the block is stored.
    pub last_header_app_hash: Option<Hash>,
    /// The application's override of `Config::timeout_commit`.
    pub next_block_commit_wait: Option<Duration>,
    /// Consensus parameter `block.max_bytes`; -1 means the protocol maximum.
    pub max_block_bytes: i64,
    /// Consensus parameter; 0 means vote extensions are off.
    pub vote_extensions_enable_height: i64,
}

#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Timeout {
    pub duration: Duration,
    pub height: i64,
    pub round: i32,
    pub step: Step,
}

impl Timeout {
    /// There is one timer. A new timeout replaces the last one scheduled, even
    /// one that has fired, only if it is for a later height, round or step.
    pub fn replaces(&self, last: &Timeout) -> bool {
        (self.height, self.round, self.step)
            > (last.height, last.round, last.step)
    }
}

/// One event for the machine. `peer` is `None` for this node's own messages. The
/// caller has already checked peer messages with `validate_basic`.
///
/// The driver writes `Proposal`, `BlockPart`, `Vote`, `PeerMaj23` and `Timeout`
/// to the write-ahead log before passing them in, and also syncs it for this
/// node's own messages. It does not log a claim that changes nothing, and does
/// not pass in a message that the log cannot take. So a replay of the log leads
/// to the same state.
#[derive(Clone, Debug)]
pub enum Input {
    /// Begin round 0 at its start time. Send once, after log replay.
    Start,
    Proposal {
        proposal: Proposal,
        peer: Option<PeerId>,
    },
    BlockPart {
        height: i64,
        round: i32,
        part: Part,
        peer: Option<PeerId>,
    },
    Vote {
        vote: Vote,
        peer: Option<PeerId>,
    },
    /// A peer says it saw +2/3 votes for `block_id` (`VoteSetMaj23Message`).
    PeerMaj23 {
        height: i64,
        round: i32,
        vote_type: VoteType,
        block_id: BlockId,
        peer: PeerId,
    },
    Timeout(Timeout),
    /// The mempool has transactions. Matters only when empty blocks are off.
    TxsAvailable,

    /// Answer to `Action::CheckProposal`.
    ProposalChecked {
        height: i64,
        round: i32,
        accepted: bool,
    },
    /// Answer to `Action::VerifyExtension`.
    ExtensionVerified {
        vote: Vote,
        peer: Option<PeerId>,
        accepted: bool,
    },
    /// Answer to `Action::Commit`: the state after executing the block.
    Committed(ChainState),
}

/// Work for the driver, to be done in order.
///
/// `CreateProposal`, `CheckProposal`, `SignVote`, `VerifyExtension` and
/// `Commit` lead to an answer. The driver may compute it elsewhere and keep
/// feeding other inputs, with one exception: between `Commit` and `Committed`
/// it holds peer messages back, because the machine would drop those for the
/// next height.
#[derive(Clone, Debug)]
pub enum Action {
    ScheduleTimeout(Timeout),

    /// Build a block (PrepareProposal) unless `valid` holds one to propose
    /// again, sync the log, sign the proposal, and feed back
    /// `Input::Proposal` and then every `Input::BlockPart` with no peer.
    CreateProposal {
        height: i64,
        round: i32,
        pol_round: i32,
        valid: Option<(Arc<Block>, Arc<PartSet>)>,
        /// Precommits for the last block. `None` at the initial height.
        last_commit: Option<ExtendedCommit>,
    },

    /// Validate the block against the state, then ask the application
    /// (ProcessProposal). Rejected by either means `accepted: false`.
    CheckProposal {
        height: i64,
        round: i32,
        block: Arc<Block>,
    },

    /// Sync the log, sign, and feed back `Input::Vote` with no peer.
    /// A signer that refuses is logged and sends nothing back.
    ///
    /// `block` is set for a precommit of a block. The driver then validates
    /// the block first and halts if it is invalid, because +2/3 prevoted it.
    /// If `extend` is set it also calls ExtendVote and signs the extension.
    SignVote {
        vote: Vote,
        block: Option<Arc<Block>>,
        extend: bool,
    },

    /// Ask the application about a peer's vote extension. The machine has
    /// checked both signatures.
    VerifyExtension {
        vote: Vote,
        peer: Option<PeerId>,
    },

    /// Decided. In order: validate the block, save it with `seen_commit`,
    /// write and sync the end-of-height log record, execute and commit, then
    /// feed back `Input::Committed`. Any failure halts the node.
    Commit {
        block: Arc<Block>,
        parts: Arc<PartSet>,
        round: i32,
        seen_commit: ExtendedCommit,
    },

    /// Two different votes by one validator, for the evidence pool.
    ReportConflictingVotes(Arc<Vote>, Arc<Vote>),

    Event(Event),
}

/// Things that happened, for gossip, subscribers and metrics.
#[derive(Clone, Debug, PartialEq, Eq)]
pub enum Event {
    /// Height, round or step changed, or the wait for more precommits began,
    /// which keeps the step. Gossiped as `NewRoundStep`.
    NewRoundStep {
        height: i64,
        round: i32,
        step: Step,
    },
    NewRound {
        height: i64,
        round: i32,
        proposer: Address,
    },
    CompleteProposal {
        height: i64,
        round: i32,
        block_id: BlockId,
    },
    /// The parts to collect changed or a block became valid. Gossiped as
    /// `NewValidBlock`.
    ValidBlock {
        height: i64,
        round: i32,
    },
    /// Gossiped as `HasVote`. Also counts as a useful message from `peer`.
    VoteAdded {
        vote: Arc<Vote>,
        peer: Option<PeerId>,
    },
    /// A useful message from `peer`.
    PartAdded {
        height: i64,
        round: i32,
        index: u32,
        peer: Option<PeerId>,
    },
    Polka {
        height: i64,
        round: i32,
    },
    Lock {
        height: i64,
        round: i32,
    },
    Relock {
        height: i64,
        round: i32,
    },
    Unlock {
        height: i64,
        round: i32,
    },
    TimeoutPropose {
        height: i64,
        round: i32,
    },
    TimeoutWait {
        height: i64,
        round: i32,
    },
    /// A message was refused. The state did not change.
    Rejected {
        peer: Option<PeerId>,
        reason: Reject,
    },
}

/// Why a message was refused.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
pub enum Reject {
    #[error("invalid proposal signature")]
    ProposalSignature,
    #[error("invalid proposal POL round")]
    ProposalPolRound,
    #[error("proposal block has too many parts")]
    TooManyParts,
    #[error("proposal block is larger than {0} bytes")]
    BlockTooLarge(i64),
    #[error("block part: {0}")]
    Part(String),
    #[error("vote: {0}")]
    Vote(#[from] VoteError),
    #[error("the application refused the vote extension")]
    Extension,
    /// The only one for which Go drops the peer.
    #[error("peer claimed +2/3 for two blocks in one round")]
    PeerMaj23,
}

/// A broken invariant. The node must stop, as Go does with CONSENSUS FAILURE.
#[derive(Clone, Debug, PartialEq, Eq, thiserror::Error)]
#[error("consensus failure: {0}")]
pub struct Halt(pub String);
